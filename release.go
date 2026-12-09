package texting

import "context"

// releaseMatter deletes every message, picture link and reminder Texting holds for a
// matter so the core can delete the matter under its retention rules. The conversations
// go too; a later text from the same number starts a new one in triage.
func (s *Server) releaseMatter(ctx context.Context, matter string) (int64, error) {
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return int64(zero), err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM reminder_schedule WHERE matter_id=$1 OR message_id IN (SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.matter_id=$1)`,
		`DELETE FROM media WHERE message_id IN (SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.matter_id=$1)`,
		`DELETE FROM messages WHERE conversation_id IN (SELECT id FROM conversations WHERE matter_id=$1)`,
	} {
		if _, err := tx.ExecContext(ctx, q, matter); err != nil {
			return int64(zero), err
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM conversations WHERE matter_id=$1`, matter)
	if err != nil {
		return int64(zero), err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return int64(zero), err
	}
	return n, tx.Commit()
}
