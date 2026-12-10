package acceptance

import (
	"strings"
	"testing"
)

// sms.provider.v1 media_filed: once a picture's bytes are saved in Texting, on the
// matter or in staging, Texting tells the provider once, so it can delete its copy.
// A picture on a matter is filed; one on no matter stays staged. Each is confirmed
// exactly once, after the save, and later passes send nothing more.
func TestMediaFiledSentOnceAfterSave(t *testing.T) {
	k, w := setup(t)
	f := k.fakes[providerA]
	f.mu.Lock()
	f.media["mf-matter"] = []byte("\xff\xd8\xff synthetic matter picture")
	f.media["mf-staged"] = []byte("\xff\xd8\xff synthetic staged picture")
	f.mu.Unlock()
	k.received(providerA, "a-in-mf-1", averyNumber, "On the matter", "mf-matter")
	k.received(providerA, "a-in-mf-2", strangerNum, "On no matter", "mf-staged")
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='mf-matter'`); got != "filed" {
		t.Fatalf("matter picture is %s", got)
	}
	if fileID := k.str(`SELECT COALESCE(file_id,'') FROM media WHERE provider_media_ref='mf-matter'`); k.Count(`SELECT COUNT(*) FROM core.files WHERE id=$1 AND matter_id=$2`, fileID, w.Matter) != 1 {
		t.Fatal("the matter picture isn't on the matter")
	}
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='mf-staged'`); got != "staged" {
		t.Fatalf("unlinked picture is %s", got)
	}
	if got := strings.Join(f.Filed(), " "); got != "mf-matter mf-staged" {
		t.Fatalf("media_filed calls: %q", got)
	}
	if k.count(`SELECT COUNT(*) FROM media WHERE provider_confirm='done'`) != 2 || k.count(`SELECT COUNT(*) FROM media WHERE provider_confirm='owed'`) != 0 {
		t.Fatal("the pictures aren't marked confirmed")
	}
	k.tick()
	k.tick()
	if n := len(f.Filed()); n != 2 {
		t.Fatalf("%d media_filed calls after more passes, want 2", n)
	}
}

// A media_filed the provider doesn't answer ok is kept owed and tried again on the
// next processor passes until it is; it never holds up filing.
func TestMediaFiledRetriedUntilOK(t *testing.T) {
	k, _ := setup(t)
	f := k.fakes[providerA]
	f.mu.Lock()
	f.media["mf-retry"] = []byte("\xff\xd8\xff synthetic retried picture")
	f.mu.Unlock()
	// The call right after the save fails, and so do the retry later in that pass and
	// the one on the next pass.
	f.failFiled(3)
	k.received(providerA, "a-in-mf-retry", averyNumber, "", "mf-retry")
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='mf-retry'`); got != "filed" {
		t.Fatalf("a failed media_filed held up filing: %s", got)
	}
	if k.count(`SELECT COUNT(*) FROM media WHERE provider_confirm='owed'`) != 1 || len(f.Filed()) != 0 {
		t.Fatal("after a failed media_filed the picture isn't owed")
	}
	k.tick()
	if k.count(`SELECT COUNT(*) FROM media WHERE provider_confirm='owed'`) != 1 || len(f.Filed()) != 0 {
		t.Fatal("after a second failure the picture isn't still owed")
	}
	k.tick()
	if got := strings.Join(f.Filed(), " "); got != "mf-retry" || k.count(`SELECT COUNT(*) FROM media WHERE provider_confirm='done'`) != 1 {
		t.Fatalf("media_filed wasn't retried until ok: %q", got)
	}
	k.tick()
	if n := len(f.Filed()); n != 1 {
		t.Fatalf("%d media_filed calls once confirmed, want 1", n)
	}
	if strings.Contains(k.logs.String(), "synthetic retried picture") {
		t.Fatal("the log holds the picture")
	}
}

// Nothing is sent for a picture whose save failed, or which the provider couldn't send:
// the provider keeps its copy. Once the save works, media_filed follows it.
func TestMediaFiledNotSentWithoutSave(t *testing.T) {
	k, _ := setup(t)
	f := k.fakes[providerA]
	f.mu.Lock()
	f.media["mf-nosave"] = []byte("\xff\xd8\xff synthetic unsaved picture")
	f.gone["mf-gone"] = true
	f.mu.Unlock()
	// The database refuses to save this one picture's bytes, as a full disk would.
	for _, q := range []string{
		`CREATE FUNCTION zz_fail_save() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		   IF NEW.provider_media_ref = 'mf-nosave' AND NEW.state = 'staged' THEN RAISE EXCEPTION 'synthetic save failure'; END IF;
		   RETURN NEW; END $$`,
		`CREATE TRIGGER zz_fail_save BEFORE UPDATE ON media FOR EACH ROW EXECUTE FUNCTION zz_fail_save()`,
	} {
		if _, err := k.mdb().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	k.received(providerA, "a-in-mf-nosave", averyNumber, "", "mf-nosave", "mf-gone")
	k.tick()
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='mf-nosave'`); got != "pending" {
		t.Fatalf("unsaved picture is %s", got)
	}
	if n := len(f.Filed()); n != 0 {
		t.Fatalf("media_filed sent %d times for pictures that weren't saved", n)
	}
	for _, q := range []string{`DROP TRIGGER zz_fail_save ON media`, `DROP FUNCTION zz_fail_save()`} {
		if _, err := k.mdb().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	k.tick()
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='mf-gone'`); got != "failed" {
		t.Fatalf("picture the provider no longer has is %s", got)
	}
	if got := strings.Join(f.Filed(), " "); got != "mf-nosave" {
		t.Fatalf("media_filed after the save worked: %q", got)
	}
}

// A provider built before media_filed existed doesn't declare it: the picture is saved
// and filed as usual and counts as confirmed, with nothing owed and nothing retried.
func TestMediaFiledSkippedForOlderProvider(t *testing.T) {
	k, _ := setup(t)
	f := k.fakes[providerB]
	f.mu.Lock()
	f.media["mf-old"] = []byte("\xff\xd8\xff synthetic older provider picture")
	f.mu.Unlock()
	k.received(providerB, "b-in-mf-old", averyNumber, "", "mf-old")
	if got := k.str(`SELECT state FROM media WHERE provider_media_ref='mf-old'`); got != "filed" && got != "staged" {
		t.Fatalf("older provider's picture is %s", got)
	}
	if got := k.str(`SELECT provider_confirm FROM media WHERE provider_media_ref='mf-old'`); got != "done" {
		t.Fatalf("older provider's picture is %q", got)
	}
	if n := len(f.Filed()); n != 0 {
		t.Fatalf("the older provider got %d media_filed calls", n)
	}
	if strings.Contains(k.logs.String(), "mf-old") {
		t.Fatal("the log names the picture's media_ref")
	}
}
