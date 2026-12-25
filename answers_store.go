package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const sendingColumns = `card_id, element, thread_id::text, approved, state, reason, copy, tries, attempts, n, asked_at, ended_at, lease`

func scanSending(row pgx.CollectableRow) (r sending, err error) {
	return r, row.Scan(&r.Card, &r.Element, &r.Thread, &r.Approved, &r.State, &r.Reason, &r.Copy, &r.Tries, &r.Attempts, &r.N, &r.Asked, &r.Ended, &r.Lease)
}

func (s *store) sendings(ctx context.Context, where string, args ...any) ([]sending, error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT `+sendingColumns+` FROM {prefix}_answers WHERE `+where), args...)
	if err != nil {
		return nil, fmt.Errorf("read the answers: %w", err)
	}
	return pgx.CollectRows(rows, scanSending)
}

func (s *store) answers(ctx context.Context, installation, card string) (map[string]sending, error) {
	list, err := s.sendings(ctx, `installation_id = $1 AND card_id = $2`, installation, card)
	byID := make(map[string]sending, len(list))
	for _, r := range list {
		byID[r.Element] = r
	}
	return byID, err
}

// mailbox is the installation's, for who does not read it.
func (s *store) mailbox(ctx context.Context, installation string) (mailbox, error) {
	b := mailbox{Installation: installation}
	err := s.pool.QueryRow(ctx, sql(`SELECT source, host, smtp, salt, board FROM {prefix}_mailboxes WHERE installation_id = $1`), installation).
		Scan(&b.Source, &b.Host, &b.SMTP, &b.Salt, &b.Board)
	if err != nil {
		return b, fmt.Errorf("read the mailbox: %w", err)
	}
	return b, nil
}

func (s *store) threadOf(ctx context.Context, installation, card string) (thread, bool, error) {
	t := thread{Card: card}
	err := s.pool.QueryRow(ctx, sql(`SELECT id::text FROM {prefix}_threads WHERE installation_id = $1 AND card_id = $2 AND card_id <> ''`), installation, card).Scan(&t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, false, nil
	}
	if err != nil {
		return t, false, fmt.Errorf("look for a card's conversation: %w", err)
	}
	return t, true, nil
}

type unansweredThread struct {
	Card  string
	Since time.Time
}

// unanswered are the cards whose last emails came after the last answer, the
// oldest first. One whose answer is on its way is not there.
func (s *store) unanswered(ctx context.Context, installation string) ([]unansweredThread, error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT t.card_id, min(m.arrived_at) AS since FROM {prefix}_threads t JOIN {prefix}_messages m ON m.thread_id = t.id
		WHERE t.installation_id = $1 AND t.card_id <> '' AND m.done AND m.element = ''
		AND m.n > (SELECT COALESCE(max(o.n), 0) FROM {prefix}_messages o WHERE o.thread_id = t.id AND o.done AND o.element <> '')
		AND NOT EXISTS (SELECT 1 FROM {prefix}_answers a WHERE a.thread_id = t.id AND a.state IN ('queued', 'opening', 'handing'))
		GROUP BY t.id ORDER BY since, t.id`), installation)
	if err != nil {
		return nil, fmt.Errorf("look for unanswered emails: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[unansweredThread])
}

// knownLetter is what the table knows of an element of the panel.
type knownLetter struct {
	MessageID, Sender string
	N                 int
}

// letters are those of a thread, by element.
func (s *store) letters(ctx context.Context, t thread) (map[string]knownLetter, error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT key, element, message_id, sender, n FROM {prefix}_messages WHERE thread_id = $1 AND done`), t.ID)
	if err != nil {
		return nil, fmt.Errorf("read the conversation: %w", err)
	}
	defer rows.Close()
	all := map[string]knownLetter{}
	for rows.Next() {
		var in shown
		var k knownLetter
		if err := rows.Scan(&in.Key, &in.Element, &k.MessageID, &k.Sender, &k.N); err != nil {
			return nil, fmt.Errorf("read the conversation: %w", err)
		}
		all[in.id()] = k
	}
	return all, rows.Err()
}

// ask notes a sending; false when somebody else did, or when this one ended.
func (s *store) ask(ctx context.Context, installation string, r sending, tries int) (bool, error) {
	tag, err := s.exec(ctx, "note an answer", `INSERT INTO {prefix}_answers AS a (installation_id, card_id, element, thread_id, approved, state, reason, tries, asked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (installation_id, card_id, element) DO UPDATE SET approved = EXCLUDED.approved, state = EXCLUDED.state, reason = EXCLUDED.reason, tries = EXCLUDED.tries,
			asked_at = EXCLUDED.asked_at, attempts = 0, ended_at = NULL, told = false, next_at = now(), lease = ''
		WHERE a.state IN ('idle', 'failed') AND a.tries = $10`,
		installation, r.Card, r.Element, r.Thread, r.Approved, r.State, r.Reason, r.Tries, r.Asked, tries)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	_, err = s.exec(ctx, "note an answer", `UPDATE {prefix}_threads SET last_at = now() WHERE id = $1`, r.Thread)
	return true, err
}

// idle takes back an answer that nobody is sending yet.
func (s *store) idle(ctx context.Context, r sending) (bool, error) {
	tag, err := s.exec(ctx, "take an answer back", `UPDATE {prefix}_answers SET state = 'idle' WHERE thread_id = $1 AND card_id = $2 AND element = $3 AND state = 'queued'`,
		r.Thread, r.Card, r.Element)
	return tag.RowsAffected() > 0, err
}

// sweep takes up what a stop left, and ends what waited too long.
func (s *store) sweep(ctx context.Context) error {
	for _, q := range []struct {
		q    string
		args []any
	}{
		{`UPDATE {prefix}_answers SET state = 'queued', lease = '', next_at = now() WHERE state = 'opening' AND lease_until < now()`, nil},
		{`UPDATE {prefix}_answers SET state = 'failed', reason = 'unknown', tries = tries + 1, ended_at = now(), told = false, next_at = now(), lease = ''
			WHERE state = 'handing' AND lease_until < now()`, nil},
		{`UPDATE {prefix}_answers SET state = 'failed', reason = CASE reason WHEN 'waiting' THEN 'unreachable' ELSE 'late' END, tries = tries + 1, ended_at = now(),
			told = false, next_at = now() WHERE state = 'queued' AND asked_at < $1`, []any{time.Now().Add(-giveUpAfter)}},
		{`UPDATE {prefix}_answers SET copy = 'missing', told = false, next_at = now() WHERE state = 'sent' AND copy = '' AND ended_at < now() - make_interval(secs => $1)`,
			[]any{sendLease.Seconds()}},
	} {
		if _, err := s.exec(ctx, "take up the answers", q.q, q.args...); err != nil {
			return err
		}
	}
	return nil
}

const (
	isDue    = `state = 'queued' AND next_at <= now()`
	isUntold = `state IN ('sent', 'failed') AND NOT told AND next_at <= now()`
)

// due are the installations that have something to send or to tell.
func (s *store) due(ctx context.Context) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT DISTINCT installation_id::text FROM {prefix}_answers WHERE `+isDue+` OR `+isUntold))
	if err != nil {
		return nil, fmt.Errorf("look for answers to send: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	all := make(map[string]bool, len(ids))
	for _, id := range ids {
		all[id] = true
	}
	return all, err
}

func (s *store) untold(ctx context.Context, installation string) ([]sending, error) {
	return s.sendings(ctx, `installation_id = $1 AND `+isUntold, installation)
}

// claim takes the answer that waits the longest, for one sender in one instance.
func (s *store) claim(ctx context.Context, installation string) (sending, bool, error) {
	rows, err := s.pool.Query(ctx, sql(`UPDATE {prefix}_answers SET state = 'opening', attempts = attempts + 1, lease = $2, lease_until = now() + make_interval(secs => $3)
		WHERE (installation_id, card_id, element) = (SELECT installation_id, card_id, element FROM {prefix}_answers WHERE installation_id = $1 AND `+isDue+`
			ORDER BY asked_at LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING `+sendingColumns), installation, rand.Text(), sendLease.Seconds())
	if err != nil {
		return sending{}, false, fmt.Errorf("take an answer: %w", err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanSending)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, fmt.Errorf("take an answer: %w", err)
	}
	return r, true, nil
}

// keepAnswer notes the answer's identifier before it leaves: the client's own
// answer finds the conversation by it, also when nobody knows that it left. The
// sender noted is who gets it, who may write in this conversation from now on.
func (s *store) keepAnswer(ctx context.Context, installation string, b mailbox, r sending, l letterOut) error {
	_, err := s.exec(ctx, "keep an answer", `INSERT INTO {prefix}_messages (installation_id, key, thread_id, message_id, sender, arrived_at, element, n)
		VALUES ($1, $2, $3, $4, $5, now(), $6, (SELECT COALESCE(max(n), 0) + 1 FROM {prefix}_messages WHERE thread_id = $3)) ON CONFLICT DO NOTHING`,
		installation, b.answerKey(r), r.Thread, b.hash(l.ID), b.hash(strings.ToLower(l.To.Address)), r.Element)
	return err
}

func (b mailbox) answerKey(r sending) string {
	return b.hash("key\n" + r.Card + "\n" + r.Element + "\n" + r.Approved)
}

// handOver is the last step before the mail server has the email: it answers
// the limit that is reached, else notes that the email may have left.
func (s *store) handOver(ctx context.Context, installation string, r sending) (reason string, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var hour, day int
		if _, err := tx.Exec(ctx, sql(`SELECT 1 FROM {prefix}_mailboxes WHERE installation_id = $1 FOR UPDATE`), installation); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, sql(`SELECT count(*) FILTER (WHERE at > now() - interval '1 hour'), count(*) FROM {prefix}_sends
			WHERE installation_id = $1 AND at > now() - interval '1 day'`), installation).Scan(&hour, &day); err != nil {
			return err
		}
		switch {
		case day >= maxAnswersADay:
			reason = reasonDay
			return nil
		case hour >= maxAnswersAnHour:
			reason = reasonHour
			return nil
		}
		tag, err := tx.Exec(ctx, sql(`UPDATE {prefix}_answers SET state = 'handing', lease_until = now() + make_interval(secs => $5)
			WHERE installation_id = $1 AND card_id = $2 AND element = $3 AND lease = $4 AND state = 'opening' AND lease_until > now()`),
			installation, r.Card, r.Element, r.Lease, sendLease.Seconds())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errLeaseLost
		}
		_, err = tx.Exec(ctx, sql(`INSERT INTO {prefix}_sends (installation_id) VALUES ($1)`), installation)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("note that an answer leaves: %w", err)
	}
	return reason, nil
}

// ended notes what became of a try; false when it is no longer this sender's.
func (s *store) ended(ctx context.Context, installation string, b mailbox, r sending, o outcome) (ours bool, err error) {
	tries, wait := r.Tries, time.Duration(0)
	switch o.state {
	case stateFailed:
		tries++
	case stateQueued:
		wait = min(firstRetry<<min(r.Attempts-1, 10), lastRetry)
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var before string
		err := tx.QueryRow(ctx, sql(`SELECT state FROM {prefix}_answers WHERE installation_id = $1 AND card_id = $2 AND element = $3 AND lease = $4
			AND state IN ('opening', 'handing') FOR UPDATE`), installation, r.Card, r.Element, r.Lease).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ours = true
		n := 0
		if o.state == stateSent {
			if err := tx.QueryRow(ctx, sql(`UPDATE {prefix}_messages SET done = true, panel_bytes = $3 WHERE installation_id = $1 AND key = $2 RETURNING n`),
				installation, b.answerKey(r), len(o.raw)+elementOverhead).Scan(&n); err != nil {
				return err
			}
		} else if before == stateHanding && o.reason != reasonUnknown {
			if _, err := tx.Exec(ctx, sql(`DELETE FROM {prefix}_sends WHERE ctid = (SELECT ctid FROM {prefix}_sends WHERE installation_id = $1 ORDER BY at DESC LIMIT 1)`), installation); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, sql(`UPDATE {prefix}_answers SET state = $4, reason = $5, tries = $6, n = $7, lease = '', told = false,
			ended_at = CASE WHEN $4 IN ('sent', 'failed') THEN now() END, next_at = now() + make_interval(secs => $8)
			WHERE installation_id = $1 AND card_id = $2 AND element = $3`),
			installation, r.Card, r.Element, o.state, o.reason, tries, n, wait.Seconds())
		return err
	})
	if err != nil {
		return false, fmt.Errorf("note what became of an answer: %w", err)
	}
	return ours, nil
}

// copied notes what became of the copy, for the panel to say when there is none.
func (s *store) copied(ctx context.Context, installation string, r sending, copied string) error {
	_, err := s.exec(ctx, "note a copy", `UPDATE {prefix}_answers SET copy = $4, told = told AND $4 = 'there', next_at = CASE WHEN $4 = 'there' THEN next_at ELSE now() END
		WHERE installation_id = $1 AND card_id = $2 AND element = $3 AND state = 'sent'`, installation, r.Card, r.Element, copied)
	return err
}

func (s *store) told(ctx context.Context, installation string, r sending, yes bool) error {
	_, err := s.exec(ctx, "note that a panel is told", `UPDATE {prefix}_answers SET told = $4, next_at = CASE WHEN $4 THEN next_at ELSE now() + make_interval(secs => $5) END
		WHERE installation_id = $1 AND card_id = $2 AND element = $3 AND state IN ('sent', 'failed')`, installation, r.Card, r.Element, yes, tellRetry.Seconds())
	return err
}
