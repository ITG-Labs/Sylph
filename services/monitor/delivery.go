package monitor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
)

func (e *Engine) enqueue(ctx context.Context, tx *sql.Tx, event, id string, level int, text string) error {
	confirmed := false
	for _, chat := range e.chats {
		var sent sql.NullInt64
		if slices.Contains(e.confirmed, chat) {
			confirmed = true
			sent = sql.NullInt64{Int64: e.reg.now().UnixNano(), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outbox(event,chat,incident_id,level,text,sent_at) VALUES(?,?,nullif(?,''),?,?,?)`,
			event, chat, id, level, text, sent); err != nil {
			return err
		}
	}
	if confirmed && level > 0 {
		_, err := tx.ExecContext(ctx, "UPDATE incidents SET delivered_level=? WHERE id=?", level, id)
		return err
	}
	return nil
}

func (e *Engine) handoffRestore(ctx context.Context, tx *sql.Tx) error {
	var id string
	var hosts int
	err := tx.QueryRowContext(ctx, "SELECT id,hosts FROM recovery_events WHERE delivered_at IS NULL").Scan(&id, &hosts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	text := fmt.Sprintf("🟠 Реестр Monitor восстановлен. Требуется повторная регистрация Collector: %d.", hosts)
	if err := e.enqueue(ctx, tx, id, "", 0, text); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE recovery_events SET delivered_at=? WHERE id=?", e.reg.now().Unix(), id)
	return err
}

func (e *Engine) Deliver(ctx context.Context) error {
	if e.msg == nil || len(e.chats) == 0 {
		return errors.New("notification recipients required")
	}
	if err := e.reg.Ready(ctx); err != nil {
		return err
	}
	if !e.reg.delivering.CompareAndSwap(false, true) {
		return nil
	}
	defer e.reg.delivering.Store(false)
	if err := e.reg.writeTrust(ctx, func(tx *sql.Tx) error { return e.handoffRestore(ctx, tx) }); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, len(e.chats))
	for i, chat := range e.chats {
		wg.Go(func() { errs[i] = e.deliverChat(ctx, chat) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (e *Engine) deliverChat(ctx context.Context, chat int64) error {
	for range 64 {
		if err := e.reg.Ready(ctx); err != nil {
			return err
		}
		var id int64
		var text string
		err := e.reg.db.QueryRowContext(ctx, `SELECT o.id,o.text FROM outbox o LEFT JOIN incidents i ON i.id=o.incident_id
			WHERE o.chat=? AND o.sent_at IS NULL AND (i.muted_until IS NULL OR i.muted_until<=?)
			ORDER BY o.id LIMIT 1`, chat, e.reg.now().UnixNano()).Scan(&id, &text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		send, cancel := context.WithTimeout(ctx, sendTimeout)
		err = e.msg.Send(send, chat, text)
		cancel()
		if err != nil {
			return errors.New("telegram notification failed")
		}
		if err := e.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE outbox SET sent_at=?1 WHERE id=?2;
				UPDATE incidents SET delivered_level=max(delivered_level,(SELECT level FROM outbox WHERE id=?2))
				WHERE id=(SELECT incident_id FROM outbox WHERE id=?2)`, e.reg.now().UnixNano(), id)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
