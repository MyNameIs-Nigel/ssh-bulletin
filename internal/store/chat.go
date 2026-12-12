package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// ErrChatLimit is returned when a key sends chat messages too quickly.
var ErrChatLimit = errors.New("you're sending messages too fast. Wait a few seconds")

// Chat quotas. They are looser than the post quota because chat lines are
// short and conversational, but still bound how fast one key can scroll
// everyone else's view.
const (
	chatBurst       = 5 // messages per chatBurstWindow seconds, per key
	chatBurstWindow = 10
	chatPerMinute   = 20 // messages per rolling minute, per key
	chatNewcomers   = 60 // messages per rolling minute shared by accounts < 24h old
)

// ChatMessage is one line in a board's live chat.
type ChatMessage struct {
	ID            int64
	BoardID       int64
	AuthorID      int64
	AuthorHandle  string
	AuthorPalette string
	AuthorRole    Role
	Body          string
	CreatedAt     int64
}

func scanChat(rows *sql.Rows) ([]ChatMessage, error) {
	defer rows.Close()
	var out []ChatMessage
	for rows.Next() {
		var c ChatMessage
		if err := rows.Scan(&c.ID, &c.BoardID, &c.AuthorID, &c.AuthorHandle, &c.AuthorPalette, &c.AuthorRole, &c.Body, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChatBefore returns up to limit visible messages older than beforeID (0 for
// the newest), oldest first.
func (st *Store) ChatBefore(ctx context.Context, boardID, beforeID, viewer int64, limit int) ([]ChatMessage, error) {
	const newest = `SELECT c.id, c.board_id, c.author_id, a.handle, a.palette,
		CASE
			WHEN a.fingerprint = (SELECT fingerprint FROM owner WHERE singleton = 1) THEN 'SU'
			WHEN EXISTS (SELECT 1 FROM admins WHERE account_id = a.id) THEN 'A'
			ELSE '' END, c.body, c.created_at
		FROM chat_messages c JOIN accounts a ON a.id = c.author_id
		WHERE c.board_id = ? AND c.deleted = 0 AND c.removed = 0
		AND NOT EXISTS (SELECT 1 FROM mutes WHERE viewer_id = ? AND muted_id = c.author_id)
		ORDER BY c.id DESC LIMIT ?`
	const older = `SELECT c.id, c.board_id, c.author_id, a.handle, a.palette,
		CASE
			WHEN a.fingerprint = (SELECT fingerprint FROM owner WHERE singleton = 1) THEN 'SU'
			WHEN EXISTS (SELECT 1 FROM admins WHERE account_id = a.id) THEN 'A'
			ELSE '' END, c.body, c.created_at
		FROM chat_messages c JOIN accounts a ON a.id = c.author_id
		WHERE c.board_id = ? AND c.deleted = 0 AND c.removed = 0
		AND NOT EXISTS (SELECT 1 FROM mutes WHERE viewer_id = ? AND muted_id = c.author_id)
		AND c.id < ?
		ORDER BY c.id DESC LIMIT ?`
	query, args := newest, []any{boardID, viewer, limit}
	if beforeID > 0 {
		query, args = older, []any{boardID, viewer, beforeID, limit}
	}
	rows, err := st.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanChat(rows)
	slices.Reverse(out)
	return out, err
}

// ChatAfter returns up to limit visible messages newer than afterID, oldest
// first.
func (st *Store) ChatAfter(ctx context.Context, boardID, afterID, viewer int64, limit int) ([]ChatMessage, error) {
	const selectChatAfter = `SELECT c.id, c.board_id, c.author_id, a.handle, a.palette,
		CASE
			WHEN a.fingerprint = (SELECT fingerprint FROM owner WHERE singleton = 1) THEN 'SU'
			WHEN EXISTS (SELECT 1 FROM admins WHERE account_id = a.id) THEN 'A'
			ELSE '' END, c.body, c.created_at
		FROM chat_messages c JOIN accounts a ON a.id = c.author_id
		WHERE c.board_id = ? AND c.id > ? AND c.deleted = 0 AND c.removed = 0
		AND NOT EXISTS (SELECT 1 FROM mutes WHERE viewer_id = ? AND muted_id = c.author_id)
		ORDER BY c.id LIMIT ?`
	rows, err := st.db.QueryContext(ctx, selectChatAfter, boardID, afterID, viewer, limit)
	if err != nil {
		return nil, err
	}
	return scanChat(rows)
}

// PostChat appends a message to a board's chat after checking the quotas in
// the same transaction.
func (st *Store) PostChat(ctx context.Context, boardID, authorID int64, body string, now int64) (ChatMessage, error) {
	const selectPostedChat = `SELECT c.id, c.board_id, c.author_id, a.handle, a.palette,
		CASE
			WHEN a.fingerprint = (SELECT fingerprint FROM owner WHERE singleton = 1) THEN 'SU'
			WHEN EXISTS (SELECT 1 FROM admins WHERE account_id = a.id) THEN 'A'
			ELSE '' END, c.body, c.created_at
		FROM chat_messages c JOIN accounts a ON a.id = c.author_id
		WHERE c.id = ?`
	tx, err := st.beginAccountWrite(ctx, authorID, now)
	if err != nil {
		return ChatMessage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM boards WHERE id = ?)`, boardID).Scan(&exists); err != nil {
		return ChatMessage{}, err
	}
	if !exists {
		return ChatMessage{}, ErrNotFound
	}
	if err := checkChatQuota(ctx, tx, authorID, now); err != nil {
		return ChatMessage{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO chat_messages (board_id, author_id, body, created_at) VALUES (?, ?, ?, ?)`,
		boardID, authorID, body, now)
	if err != nil {
		return ChatMessage{}, err
	}
	id, _ := res.LastInsertId()
	rows, err := tx.QueryContext(ctx, selectPostedChat, id)
	if err != nil {
		return ChatMessage{}, err
	}
	msgs, err := scanChat(rows)
	if err != nil {
		return ChatMessage{}, err
	}
	if len(msgs) != 1 {
		return ChatMessage{}, ErrNotFound
	}
	return msgs[0], tx.Commit()
}

func checkChatQuota(ctx context.Context, tx *sql.Tx, authorID, now int64) error {
	var burst, minute int
	if err := tx.QueryRowContext(ctx, `SELECT
		COUNT(*) FILTER (WHERE created_at > ?), COUNT(*)
		FROM chat_messages WHERE author_id = ? AND created_at > ?`,
		now-chatBurstWindow, authorID, now-60).Scan(&burst, &minute); err != nil {
		return err
	}
	if burst >= chatBurst || minute >= chatPerMinute {
		return ErrChatLimit
	}
	var created int64
	if err := tx.QueryRowContext(ctx, `SELECT created_at FROM accounts WHERE id = ?`, authorID).Scan(&created); err != nil {
		return err
	}
	const day = 24 * 60 * 60
	if created <= now-day {
		return nil
	}
	var shared int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_messages c JOIN accounts a ON a.id = c.author_id
		WHERE c.created_at > ? AND a.created_at > ?`, now-60, now-day).Scan(&shared); err != nil {
		return err
	}
	if shared >= chatNewcomers {
		return ErrNewcomerLimit
	}
	return nil
}

// DeleteChat withdraws the actor's own message and blanks its body.
func (st *Store) DeleteChat(ctx context.Context, actorID, id, now int64) (int64, error) {
	tx, err := st.beginAccountWrite(ctx, actorID, now)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	boardID, authorID, gone, err := findChat(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if authorID != actorID {
		return 0, ErrForbidden
	}
	if gone {
		return 0, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_messages SET deleted = 1, body = '' WHERE id = ?`, id); err != nil {
		return 0, err
	}
	return boardID, tx.Commit()
}

// RemoveChat hides a message on staff authority. The body is kept, with who
// removed it and when, so the decision can be audited.
func (st *Store) RemoveChat(ctx context.Context, actorID, id, now int64) (int64, error) {
	tx, err := st.beginAccountWrite(ctx, actorID, now)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	role, err := accountRole(ctx, tx, actorID)
	if err != nil {
		return 0, err
	}
	if !role.CanModerate() {
		return 0, ErrForbidden
	}
	target := ModerationTarget{Kind: ChatTarget, ID: id}
	evidence, err := captureEvidence(ctx, tx, target, true)
	if err != nil {
		return 0, err
	}
	boardID, err := removeChat(ctx, tx, actorID, id, now)
	if err != nil {
		return 0, err
	}
	if _, err := resolveReports(ctx, tx, target); err != nil {
		return 0, err
	}
	if _, err := logModeration(ctx, tx, actorID, target, Removed, "Removed from chat", evidence, now, 0); err != nil {
		return 0, err
	}
	return boardID, tx.Commit()
}

func removeChat(ctx context.Context, tx *sql.Tx, actorID, id, now int64) (int64, error) {
	boardID, _, gone, err := findChat(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if gone {
		return 0, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_messages SET removed = 1, removed_by = ?, removed_at = ? WHERE id = ?`,
		actorID, now, id); err != nil {
		return 0, err
	}
	return boardID, nil
}

func findChat(ctx context.Context, tx *sql.Tx, id int64) (boardID, authorID int64, gone bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT board_id, author_id, deleted = 1 OR removed = 1 FROM chat_messages WHERE id = ?`, id).
		Scan(&boardID, &authorID, &gone)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return
}
