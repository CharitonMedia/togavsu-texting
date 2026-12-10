package acceptance

import (
	"net/http"
	"testing"
)

// A core matter merge moves the merged matter's texts to the surviving matter. The
// database guards let the conversation and its record files move from one matter to
// another, and nothing is deleted; they still refuse taking a conversation off a matter.
func TestMatterMergeMovesTexts(t *testing.T) {
	k, w := setup(t)
	k.fakes[providerA].media["merge-pic"] = []byte("\xff\xd8\xff synthetic merged picture")
	k.received(providerA, "a-in-merge", averyNumber, "Kept through the merge", "merge-pic")
	msg := k.str(`SELECT id FROM messages WHERE provider_message_id='a-in-merge'`)
	conv := k.convFor(averyNumber)
	if got := k.str(`SELECT state FROM record_files WHERE message_id=$1 AND seq=0`, msg); got != "filed" {
		t.Fatalf("record %s, want filed", got)
	}
	records := k.count(`SELECT COUNT(*) FROM record_files`)
	survivor := k.openMatter("Sample v. Placeholder (surviving)", w.County)
	var res struct {
		SurvivorID string `json:"survivor_id"`
		Relinked   []struct {
			ModuleID string `json:"module_id"`
			Rows     int    `json:"rows"`
		} `json:"modules_relinked"`
	}
	k.decode(k.Admin.Must(http.StatusOK, "POST", "/api/v1/matters/"+w.Matter+"/merge", map[string]any{"survivor_id": survivor}), &res)
	moved := 0
	for _, r := range res.Relinked {
		if r.ModuleID == "texting" {
			moved += r.Rows
		}
	}
	if res.SurvivorID != survivor || moved == 0 {
		t.Fatalf("merge answer %+v", res)
	}
	if k.count(`SELECT COUNT(*) FROM conversations WHERE id=$1 AND matter_id=$2`, conv, survivor) != 1 {
		t.Fatal("the conversation didn't move to the surviving matter")
	}
	if k.count(`SELECT COUNT(*) FROM record_files WHERE matter_id=$1`, w.Matter) != 0 || k.count(`SELECT COUNT(*) FROM record_files`) != records {
		t.Fatal("the record files didn't move with the merge, or some went")
	}
	if k.count(`SELECT COUNT(*) FROM messages WHERE id=$1 AND body='Kept through the merge'`, msg) != 1 || k.count(`SELECT COUNT(*) FROM media WHERE message_id=$1 AND state='filed'`, msg) != 1 {
		t.Fatal("the merge lost the text or its picture")
	}
	if _, err := k.mdb().Exec(`UPDATE conversations SET matter_id=NULL WHERE id=$1`, conv); err == nil {
		t.Fatal("the guard let the merged conversation off its matter")
	}
}
