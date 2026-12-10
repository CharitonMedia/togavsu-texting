package texting

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"time"
)

// fetchMedia gets each inbound picture through the provider's media operation, then files
// it on the conversation's matter or stages it until the conversation is linked. A
// temporary failure returns an error with the picture still pending.
func (s *Server) fetchMedia(ctx context.Context, msgID, provider string) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT id,provider_media_ref FROM media WHERE message_id=$1 AND direction='in' AND state='pending' ORDER BY created_at,id`, msgID)
	if err != nil {
		return err
	}
	type ref struct{ id, ref string }
	list := []ref{}
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.ref); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	var convID, from string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT c.id,c.outside_e164 FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=$1`, msgID).Scan(&convID, &from); err != nil {
		return err
	}
	for i, r := range list {
		var out struct {
			ContentType string `json:"content_type"`
			Bytes       string `json:"bytes_base64"`
		}
		if err := s.providerCall(ctx, provider, "media", "", map[string]any{"media_ref": r.ref}, &out); err != nil {
			// The provider answering that the picture is gone, too large or unknown is
			// final. Anything else (the provider or the core not answering, or asking
			// Texting to slow down) leaves the picture pending, and the error keeps the
			// delivery pending for a retry.
			var ae *apiError
			if !errors.As(err, &ae) || ae.Status >= http.StatusInternalServerError || ae.Status == http.StatusTooManyRequests || ae.Code == "unavailable" {
				return err
			}
			detail := "The provider couldn't send this picture."
			if ae.Code == "expired" || ae.Code == "too_large" {
				detail = ae.Message
			}
			if _, err := s.c.DB.ExecContext(ctx, `UPDATE media SET state='failed',detail=$2,updated_at=$3 WHERE id=$1`, r.id, detail, s.now()); err != nil {
				return err
			}
			continue
		}
		data, err := base64.StdEncoding.DecodeString(out.Bytes)
		if err != nil {
			if _, err := s.c.DB.ExecContext(ctx, `UPDATE media SET state='failed',detail=$2,updated_at=$3 WHERE id=$1`, r.id, "The picture the provider sent couldn't be read.", s.now()); err != nil {
				return err
			}
			continue
		}
		name := mediaName(from, s.now().Format("2006-01-02"), i, out.ContentType)
		// The bytes and the owed media_filed are saved together. Only once this has
		// committed does Texting tell the provider it may let go of its copy.
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE media SET state='staged',staged=$2,staged_at=$3,content_type=$4,file_name=$5,size_bytes=$6,updated_at=$3,provider_confirm='owed' WHERE id=$1`,
			r.id, data, s.now(), out.ContentType, name, len(data)); err != nil {
			return err
		}
		s.confirmMedia(ctx, r.id, provider, r.ref)
	}
	s.fileStaged(ctx, "", convID)
	return nil
}

// confirmMedia tells the provider, with media_filed, that Texting has saved one
// picture's bytes, so the provider may delete its own copy. It never holds up filing:
// a failure leaves the picture owed, and the processor tries again each pass until the
// provider answers ok. A provider that doesn't offer media_filed (one built before it
// existed) has nothing to wait for, so the picture counts as confirmed. It reports
// whether the provider can be tried again this pass.
func (s *Server) confirmMedia(ctx context.Context, id, provider, ref string) bool {
	err := s.providerCall(ctx, provider, "media_filed", "", map[string]any{"media_ref": ref}, nil)
	var ae *apiError
	if err != nil && !(errors.As(err, &ae) && ae.Code == "not_found") {
		s.c.Log.Printf("texting: telling provider %s that picture %s is saved waits: %s", provider, id, errCode(err))
		return false
	}
	if _, err := s.c.DB.ExecContext(ctx, `UPDATE media SET provider_confirm='done' WHERE id=$1 AND provider_confirm='owed'`, id); err != nil {
		s.c.Log.Printf("texting: noting picture %s confirmed: %v", id, err)
	}
	return true
}

// confirmOwedMedia repeats media_filed for every picture whose provider hasn't answered
// ok yet, oldest first. A provider that fails is left for the next pass.
func (s *Server) confirmOwedMedia(ctx context.Context) error {
	rows, err := s.c.DB.QueryContext(ctx, `SELECT md.id,m.provider,md.provider_media_ref FROM media md JOIN messages m ON m.id=md.message_id
		WHERE md.provider_confirm='owed' ORDER BY md.staged_at,md.id LIMIT 200`)
	if err != nil {
		return err
	}
	type owed struct{ id, provider, ref string }
	var list []owed
	for rows.Next() {
		var o owed
		var ref sql.NullString
		if err := rows.Scan(&o.id, &o.provider, &ref); err != nil {
			rows.Close()
			return err
		}
		o.ref = ref.String
		list = append(list, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	down := map[string]bool{}
	for _, o := range list {
		if down[o.provider] {
			continue
		}
		if !s.confirmMedia(ctx, o.id, o.provider, o.ref) {
			down[o.provider] = true
		}
	}
	return nil
}

func mediaName(from, day string, i int, contentType string) string {
	ext := ""
	if exts, _ := mime.ExtensionsByType(contentType); len(exts) > zero {
		ext = exts[zero]
		for _, e := range exts {
			if e == ".jpg" || e == ".png" || e == ".pdf" || e == ".gif" {
				ext = e
			}
		}
	}
	name := "Text from " + displayPhone(from) + " " + day
	if i > zero {
		name += " (" + itoa(i+one) + ")"
	}
	return name + ext
}

func itoa(n int) string {
	if n == zero {
		return "0"
	}
	neg := n < zero
	if neg {
		n = -n
	}
	var b []byte
	for n > zero {
		b = append([]byte{byte('0' + n%ten)}, b...)
		n /= ten
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

// fileStaged files a linked conversation's staged pictures as core record files on its
// matter, so nobody can change or delete them. A walled matter refuses the module's own
// token; they wait for a viewer inside the wall, and a try whose answer was lost is found
// on the matter rather than filed twice. It returns the first failure, or nil when every
// picture it could claim is filed.
func (s *Server) fileStaged(ctx context.Context, tok, convID string) error {
	var matter sql.NullString
	if err := s.c.DB.QueryRowContext(ctx, `SELECT matter_id FROM conversations WHERE id=$1`, convID).Scan(&matter); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !matter.Valid {
		return nil
	}
	list, err := queryIDs(ctx, s.c.DB, `SELECT md.id FROM media md JOIN messages m ON m.id=md.message_id
		WHERE m.conversation_id=$1 AND md.direction='in' AND md.state='staged' ORDER BY md.created_at,md.id`, convID)
	if err != nil {
		return err
	}
	var first error
	for _, id := range list {
		if err := s.filePicture(ctx, tok, matter.String, id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// filePicture files one staged picture. Only one worker files a picture at a time: the
// assign, the processor and two people opening the thread at once each try to claim it,
// and the ones that don't get it leave it to the one that did.
func (s *Server) filePicture(ctx context.Context, tok, matter, id string) error {
	conn, err := s.c.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext('texting.media:'||$1))`, id).Scan(&got); err != nil {
		return err
	}
	if !got {
		return nil
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtext('texting.media:'||$1))`, id)
	}()
	var state, name, ct string
	var data []byte
	var tries int
	var maybeFiled bool
	if err := conn.QueryRowContext(ctx, `SELECT state,file_name,content_type,staged,file_attempts,maybe_filed FROM media WHERE id=$1`, id).Scan(&state, &name, &ct, &data, &tries, &maybeFiled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if state != mediaStaged {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `UPDATE media SET file_attempts=file_attempts+1,updated_at=$2 WHERE id=$1`, id, s.now()); err != nil {
		return err
	}
	fileID := ""
	if tries > zero && maybeFiled {
		// An earlier try may have reached the core before its answer was lost.
		var complete bool
		fileID, complete, err = s.findEarlier(ctx, conn, tableMedia, id, tok, matter, originReceived, hashOf(string(data)), name)
		if err == nil && fileID == "" && !complete {
			err = errStillLooking
		}
		// Once every candidate was read, an earlier copy is fileID, or there is none.
		maybeFiled = err != nil
	}
	if err == nil && fileID == "" {
		if _, err = conn.ExecContext(ctx, `UPDATE media SET maybe_filed=true WHERE id=$1`, id); err != nil {
			return err
		}
		fileID, err = s.publishRecord(ctx, tok, "media:"+id, matter, name, ct, originReceived, data)
		if err != nil {
			// Only a try whose answer may have been lost can have filed a copy. An earlier
			// lost try still counts until a search has read every candidate.
			_, _ = conn.ExecContext(ctx, `UPDATE media SET maybe_filed=$2 WHERE id=$1`, id, maybeFiled || mayHaveFiled(err))
		}
	}
	if err != nil {
		s.c.Log.Printf("texting: filing picture %s waits: %s", id, filingCode(err))
		_, _ = conn.ExecContext(ctx, `UPDATE media SET detail=$2,updated_at=$3 WHERE id=$1 AND state='staged'`, id, "Not filed yet. "+filingReason(err), s.now())
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE media SET state='filed',file_id=$2,staged=NULL,detail='',updated_at=$3 WHERE id=$1 AND state='staged'`, id, fileID, s.now())
	return err
}

func errCode(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return "error"
}

// expireMedia deletes staged pictures older than unmatched_media_days on conversations
// that are on no matter; the conversation shows "Picture expired" in their place. A
// picture on a matter is never deleted: it waits until it can be filed. Each conversation
// is locked and checked again before its pictures go, as the spam sweep does, so an
// assign that commits at the same moment either waits for this or wins and keeps them.
func (s *Server) expireMedia(ctx context.Context) error {
	values, _, err := s.settings(withSettingsCache(ctx))
	if err != nil {
		return err
	}
	days, err := intSetting(values, "unmatched_media_days")
	if err != nil {
		return err
	}
	cutoff := s.now().AddDate(zero, zero, -days)
	convs, err := queryIDs(ctx, s.c.DB, `SELECT DISTINCT c.id FROM media md JOIN messages m ON m.id=md.message_id JOIN conversations c ON c.id=m.conversation_id
		WHERE md.state='staged' AND md.staged_at < $1 AND c.matter_id IS NULL ORDER BY c.id`, cutoff)
	if err != nil {
		return err
	}
	for _, conv := range convs {
		if err := s.expireIn(ctx, conv, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) expireIn(ctx context.Context, convID string, cutoff time.Time) error {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var matter sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT matter_id FROM conversations WHERE id=$1 FOR UPDATE`, convID).Scan(&matter); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if matter.Valid {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media SET state='expired',staged=NULL,detail=$3,updated_at=$4 WHERE state='staged' AND staged_at < $2
		AND message_id IN (SELECT id FROM messages WHERE conversation_id=$1)`, convID, cutoff, pictureExpired, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

type coreFile struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	MatterID         *string `json:"matter_id"`
	SharedWithClient bool    `json:"shared_with_client"`
	AttorneyOnly     bool    `json:"attorney_only"`
	TrashedAt        *string `json:"trashed_at"`
}

// checkAttachments allows only files on the conversation's matter, and with
// attach_only_shared_files on, only files shared with the client (MOD-TXT-09).
func (s *Server) checkAttachments(ctx context.Context, values map[string]string, conv convRow, o outText) error {
	if len(o.Files) == zero {
		return nil
	}
	if conv.MatterID == "" {
		return unprocessable("Link this conversation to a matter before attaching files.")
	}
	for _, id := range o.Files {
		var f coreFile
		if err := s.call(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(id), o.Token, nil, &f); err != nil {
			if isRefused(err) {
				return unprocessable("One of the attached files isn't on this matter or you can't see it.")
			}
			return err
		}
		if f.MatterID == nil || *f.MatterID != conv.MatterID || f.TrashedAt != nil {
			return unprocessable("Attach only files on this conversation's matter.")
		}
		if on(values, "attach_only_shared_files") && !f.SharedWithClient {
			return &inputError{Status: http.StatusUnprocessableEntity, Code: "not_shared", Msg: "\"" + f.Name + "\" isn't shared with the client. Share it with the client first, or pick a shared file."}
		}
	}
	return nil
}

type fileView struct {
	ID     string
	Name   string
	Shared bool
}

// matterFiles is the attach picker: the matter's files the viewer can see.
func (s *Server) matterFiles(ctx context.Context, tok, matter string, sharedOnly bool) ([]fileView, error) {
	rows, err := s.coreList(ctx, "/api/v1/files?matter_id="+url.QueryEscape(matter), tok)
	if err != nil {
		return nil, err
	}
	out := []fileView{}
	for _, raw := range rows {
		var f coreFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		if f.TrashedAt != nil || (sharedOnly && !f.SharedWithClient) {
			continue
		}
		out = append(out, fileView{ID: f.ID, Name: f.Name, Shared: f.SharedWithClient})
	}
	return out, nil
}

// releaseFile drops Texting's link to a trashed file so the core can purge it, but only
// for a picture or attachment on a conversation that is on no matter. A text's pictures
// and files on a matter are kept with the text.
func (s *Server) releaseFile(ctx context.Context, fileID string) (int64, error) {
	var kept int
	if err := s.c.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM media md JOIN messages m ON m.id=md.message_id JOIN conversations c ON c.id=m.conversation_id
		WHERE md.file_id=$1 AND c.matter_id IS NOT NULL)+(SELECT COUNT(*) FROM record_files WHERE file_id=$1)`, fileID).Scan(&kept); err != nil {
		return int64(zero), err
	}
	if kept > zero {
		return int64(zero), errFileKept
	}
	res, err := s.c.DB.ExecContext(ctx, `UPDATE media SET file_id=NULL,state='released',detail='Released for purge',updated_at=$2 WHERE file_id=$1
		AND message_id IN (SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.matter_id IS NULL)`, fileID, s.now())
	if err != nil {
		return int64(zero), err
	}
	return res.RowsAffected()
}

var errFileKept = conflict("kept_as_record", "That file belongs to a text on a matter, and texts on a matter are kept as records with their pictures and files, so Texting keeps its link to it.")
