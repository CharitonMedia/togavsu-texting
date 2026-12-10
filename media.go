package texting

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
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
		if _, err := s.c.DB.ExecContext(ctx, `UPDATE media SET state='staged',staged=$2,staged_at=$3,content_type=$4,file_name=$5,size_bytes=$6,updated_at=$3 WHERE id=$1`,
			r.id, data, s.now(), out.ContentType, name, len(data)); err != nil {
			return err
		}
	}
	s.fileStaged(ctx, "", convID)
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
// on the matter rather than filed twice.
func (s *Server) fileStaged(ctx context.Context, tok, convID string) {
	var matter string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT COALESCE(matter_id,'') FROM conversations WHERE id=$1`, convID).Scan(&matter); err != nil || matter == "" {
		return
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT md.id,md.file_name,md.content_type,md.staged FROM media md JOIN messages m ON m.id=md.message_id
		WHERE m.conversation_id=$1 AND md.direction='in' AND md.state='staged' ORDER BY md.created_at,md.id`, convID)
	if err != nil {
		return
	}
	type staged struct {
		id, name, ct string
		data         []byte
	}
	list := []staged{}
	for rows.Next() {
		var st staged
		if rows.Scan(&st.id, &st.name, &st.ct, &st.data) == nil {
			list = append(list, st)
		}
	}
	rows.Close()
	for _, st := range list {
		fileID, err := s.alreadyFiled(ctx, tok, matter, st.name, hashOf(string(st.data)))
		if err == nil && fileID == "" {
			fileID, err = s.publishRecord(ctx, tok, "media:"+st.id, matter, st.name, st.ct, originReceived, st.data)
		}
		if err != nil {
			s.c.Log.Printf("texting: filing picture %s waits: %s", st.id, filingCode(err))
			_, _ = s.c.DB.ExecContext(ctx, `UPDATE media SET detail=$2,updated_at=$3 WHERE id=$1 AND state='staged'`, st.id, "Not filed yet. "+filingReason(err), s.now())
			continue
		}
		_, _ = s.c.DB.ExecContext(ctx, `UPDATE media SET state='filed',file_id=$2,staged=NULL,detail='',updated_at=$3 WHERE id=$1 AND state='staged'`, st.id, fileID, s.now())
	}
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
// picture on a matter is never deleted: it waits until it can be filed.
func (s *Server) expireMedia(ctx context.Context) error {
	values, _, err := s.settings(withSettingsCache(ctx))
	if err != nil {
		return err
	}
	days, err := intSetting(values, "unmatched_media_days")
	if err != nil {
		return err
	}
	_, err = s.c.DB.ExecContext(ctx, `UPDATE media SET state='expired',staged=NULL,detail=$2,updated_at=$3 WHERE state='staged' AND staged_at < $1
		AND message_id IN (SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.matter_id IS NULL)`,
		s.now().AddDate(zero, zero, -days), pictureExpired, s.now())
	return err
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
