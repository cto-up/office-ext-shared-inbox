package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrations make the service's own tables. None holds a word of an email, a
// name or an address: message_id, sender and key are hashes made with the
// mailbox's own salt.
var migrations = []string{
	`CREATE TABLE {prefix}_mailboxes (
		installation_id uuid PRIMARY KEY REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		source text NOT NULL,
		host text NOT NULL,
		salt bytea NOT NULL,
		board text NOT NULL DEFAULT '',
		uid_validity bigint NOT NULL DEFAULT 0,
		last_uid bigint NOT NULL DEFAULT 0,
		lease text NOT NULL DEFAULT '',
		lease_until timestamptz NOT NULL DEFAULT '-infinity',
		failing_since timestamptz,
		told_at timestamptz
	);
	CREATE TABLE {prefix}_threads (
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		card_id text NOT NULL DEFAULT '',
		ref text NOT NULL,
		creating boolean NOT NULL DEFAULT false,
		follows text NOT NULL DEFAULT '',
		last_at timestamptz NOT NULL DEFAULT now(),
		created_at timestamptz NOT NULL DEFAULT now(),
		checked_at timestamptz NOT NULL DEFAULT now()
	);
	CREATE INDEX {prefix}_threads_checked ON {prefix}_threads (installation_id, checked_at);
	CREATE TABLE {prefix}_messages (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		key text NOT NULL,
		thread_id uuid NOT NULL REFERENCES {prefix}_threads (id) ON DELETE CASCADE,
		message_id text NOT NULL,
		sender text NOT NULL,
		n integer NOT NULL,
		arrived_at timestamptz NOT NULL,
		created_at timestamptz NOT NULL DEFAULT now(),
		files text[] NOT NULL DEFAULT '{}',
		panel_bytes integer NOT NULL DEFAULT 0,
		done boolean NOT NULL DEFAULT false,
		PRIMARY KEY (installation_id, key)
	);
	CREATE INDEX {prefix}_messages_message_id ON {prefix}_messages (installation_id, message_id);
	CREATE INDEX {prefix}_messages_sender ON {prefix}_messages (installation_id, sender, arrived_at);
	CREATE UNIQUE INDEX {prefix}_messages_thread ON {prefix}_messages (thread_id, n);
	CREATE TABLE {prefix}_seen (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		hash text NOT NULL,
		at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (installation_id, hash)
	);
	CREATE TABLE {prefix}_counts (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		day date NOT NULL,
		reason text NOT NULL,
		n integer NOT NULL DEFAULT 0,
		told boolean NOT NULL DEFAULT false,
		PRIMARY KEY (installation_id, day, reason)
	);`,
	// approved is a hash of the text and of who gets it.
	`ALTER TABLE {prefix}_mailboxes ADD COLUMN smtp text NOT NULL DEFAULT '';
	ALTER TABLE {prefix}_messages ADD COLUMN element text NOT NULL DEFAULT '';
	CREATE TABLE {prefix}_answers (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		card_id text NOT NULL,
		element text NOT NULL,
		thread_id uuid NOT NULL REFERENCES {prefix}_threads (id) ON DELETE CASCADE,
		approved text NOT NULL,
		state text NOT NULL,
		reason text NOT NULL DEFAULT '',
		tries integer NOT NULL DEFAULT 0,
		attempts integer NOT NULL DEFAULT 0,
		n integer NOT NULL DEFAULT 0,
		copy text NOT NULL DEFAULT '',
		told boolean NOT NULL DEFAULT false,
		asked_at timestamptz NOT NULL,
		ended_at timestamptz,
		next_at timestamptz NOT NULL DEFAULT now(),
		lease text NOT NULL DEFAULT '',
		lease_until timestamptz NOT NULL DEFAULT '-infinity',
		PRIMARY KEY (installation_id, card_id, element)
	);
	CREATE INDEX {prefix}_answers_waiting ON {prefix}_answers (next_at) WHERE state IN ('queued', 'opening', 'handing') OR NOT told;
	CREATE TABLE {prefix}_sends (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		at timestamptz NOT NULL DEFAULT now()
	);
	CREATE INDEX {prefix}_sends_at ON {prefix}_sends (installation_id, at);`,
}

const (
	leaseTime = 90 * time.Second
	// threadKept is how long a conversation nobody writes in is remembered: an
	// answer after that makes a new card.
	threadKept = 365 * 24 * time.Hour
	countsKept = 90 * 24 * time.Hour
	// checkEvery is how often a conversation's card is looked at: one that is
	// deleted takes the conversation with it well within a day. A recent one is
	// looked at more often, for an answer whose event never came.
	checkEvery       = 12 * time.Hour
	checkRecentEvery = time.Hour
	recent           = 3 * 24 * time.Hour
	// lookedAt is how many identifiers of the emails before it are looked up
	// for one email.
	lookedAt = 100
)

var errLeaseLost = errors.New("another instance reads this mailbox, or its settings changed")

type store struct{ pool *pgxpool.Pool }

func openStore(s officeext.Store) (*store, error) {
	pg, ok := s.(*officeext.PostgresStore)
	if !ok {
		return nil, errors.New("this service needs a database: set DATABASE_URL")
	}
	return &store{pg.Pool()}, nil
}

// sql writes the tables' prefix, as in the migrations.
func sql(q string) string { return strings.ReplaceAll(q, "{prefix}", "ctoup_inbox") }

func (s *store) exec(ctx context.Context, what, q string, args ...any) (pgconn.CommandTag, error) {
	tag, err := s.pool.Exec(ctx, sql(q), args...)
	if err != nil {
		return tag, fmt.Errorf("%s: %w", what, err)
	}
	return tag, nil
}

// mailbox is one installation's.
type mailbox struct {
	Installation, Source, Host, Board string
	// SMTP is where answers leave from, "" when that is not known.
	SMTP              string
	Salt              []byte
	Validity, LastUID uint32
	Lease             string
}

// hash tells two texts apart and says nothing of them to who has the database
// alone; the same text gives another hash in another mailbox.
func (b mailbox) hash(text string) string {
	h := hmac.New(sha256.New, b.Salt)
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil))
}

// configure keeps the place in a mailbox whose source is the same, and starts
// from the emails to come in another one. Whoever reads the old one stops.
func (s *store) configure(ctx context.Context, installation, source, host, smtp string) error {
	// What waits was to leave from the address there was.
	if _, err := s.exec(ctx, "stop the answers", `UPDATE {prefix}_answers SET state = 'failed', reason = 'settings', tries = tries + 1, ended_at = now(), told = false,
		next_at = now(), lease = '' WHERE installation_id = $1 AND state IN ('queued', 'opening')
		AND NOT EXISTS (SELECT 1 FROM {prefix}_mailboxes WHERE installation_id = $1 AND source = $2)`, installation, source); err != nil {
		return err
	}
	salt := make([]byte, 32)
	_, _ = rand.Read(salt)
	_, err := s.exec(ctx, "save the mailbox", `INSERT INTO {prefix}_mailboxes AS b (installation_id, source, host, salt, smtp) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (installation_id) DO UPDATE SET source = EXCLUDED.source, host = EXCLUDED.host, smtp = EXCLUDED.smtp, failing_since = NULL, told_at = NULL,
			uid_validity = CASE WHEN b.source = EXCLUDED.source THEN b.uid_validity ELSE 0 END,
			last_uid = CASE WHEN b.source = EXCLUDED.source THEN b.last_uid ELSE 0 END,
			lease = CASE WHEN b.source = EXCLUDED.source THEN b.lease ELSE '' END,
			lease_until = CASE WHEN b.source = EXCLUDED.source THEN b.lease_until ELSE '-infinity' END`,
		installation, source, host, salt, smtp)
	return err
}

// lease gives the mailbox to one reader, in one instance; false when another
// has it, or when the settings are being changed.
func (s *store) lease(ctx context.Context, installation, source string) (mailbox, bool, error) {
	b := mailbox{Installation: installation, Lease: rand.Text()}
	err := s.pool.QueryRow(ctx, sql(`UPDATE {prefix}_mailboxes SET lease = $3, lease_until = now() + make_interval(secs => $4)
		WHERE installation_id = $1 AND source = $2 AND lease_until < now()
		RETURNING source, host, smtp, salt, board, uid_validity, last_uid`),
		installation, source, b.Lease, leaseTime.Seconds()).Scan(&b.Source, &b.Host, &b.SMTP, &b.Salt, &b.Board, &b.Validity, &b.LastUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, false, nil
	}
	if err != nil {
		return b, false, fmt.Errorf("take the mailbox: %w", err)
	}
	return b, true, nil
}

func (s *store) renew(ctx context.Context, b mailbox) error {
	return s.held(ctx, b, `lease_until = now() + make_interval(secs => $3)`, leaseTime.Seconds())
}

func (s *store) release(ctx context.Context, b mailbox) error {
	return s.held(ctx, b, `lease_until = '-infinity', lease = ''`)
}

func (s *store) save(ctx context.Context, b mailbox, validity, uid uint32) error {
	return s.held(ctx, b, `uid_validity = $3, last_uid = $4`, int64(validity), int64(uid))
}

func (s *store) setBoard(ctx context.Context, b mailbox, board string) error {
	return s.held(ctx, b, `board = $3`, board)
}

// held changes the mailbox as long as b is still its reader.
func (s *store) held(ctx context.Context, b mailbox, set string, args ...any) error {
	tag, err := s.exec(ctx, "change the mailbox", `UPDATE {prefix}_mailboxes SET `+set+` WHERE installation_id = $1 AND lease = $2`,
		append([]any{b.Installation, b.Lease}, args...)...)
	if err == nil && tag.RowsAffected() == 0 {
		return errLeaseLost
	}
	return err
}

// failing notes a failure, and answers for how long the mailbox has not been
// read when nobody was told yet.
func (s *store) failing(ctx context.Context, b mailbox) (since time.Duration, told bool, err error) {
	var seconds float64
	err = s.pool.QueryRow(ctx, sql(`UPDATE {prefix}_mailboxes SET failing_since = COALESCE(failing_since, now()) WHERE installation_id = $1
		RETURNING EXTRACT(EPOCH FROM now() - failing_since)::float8, told_at IS NOT NULL`), b.Installation).Scan(&seconds, &told)
	if err != nil {
		return 0, false, fmt.Errorf("note that the mailbox is not read: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), told, nil
}

func (s *store) toldOfFailure(ctx context.Context, b mailbox) error {
	return s.held(ctx, b, `told_at = now()`)
}

func (s *store) works(ctx context.Context, b mailbox) error {
	return s.held(ctx, b, `failing_since = NULL, told_at = NULL`)
}

func (s *store) seen(ctx context.Context, b mailbox, hash string) (bool, error) {
	var yes bool
	err := s.pool.QueryRow(ctx, sql(`SELECT EXISTS (SELECT 1 FROM {prefix}_seen WHERE installation_id = $1 AND hash = $2)`), b.Installation, hash).Scan(&yes)
	return yes, err
}

func (s *store) markSeen(ctx context.Context, b mailbox, hash string) error {
	_, err := s.exec(ctx, "remember an email", `INSERT INTO {prefix}_seen (installation_id, hash) VALUES ($1, $2)
		ON CONFLICT (installation_id, hash) DO UPDATE SET at = now()`, b.Installation, hash)
	return err
}

// thread is a conversation, and the card that holds it.
type thread struct {
	ID, Card, Ref string
	// Creating says that a card was asked for and that no answer was kept.
	Creating bool
	Follows  string
	Created  time.Time
}

// Why a card says that it follows an earlier conversation.
const (
	followsEarlier = "earlier"
	followsOther   = "other sender"
)

// message is one email of a thread.
type message struct {
	Key, Thread string
	N           int
	Created     time.Time
	// Files are what became of its files so far, in order: "" for one on the
	// card, else why it is not.
	Files []string
	Done  bool
}

func (s *store) message(ctx context.Context, b mailbox, key string) (message, thread, bool, error) {
	var m message
	var t thread
	err := s.pool.QueryRow(ctx, sql(`SELECT m.key, m.thread_id::text, m.n, m.created_at, m.files, m.done, t.id::text, t.card_id, t.ref, t.creating, t.follows, t.created_at
		FROM {prefix}_messages m JOIN {prefix}_threads t ON t.id = m.thread_id WHERE m.installation_id = $1 AND m.key = $2`), b.Installation, key).
		Scan(&m.Key, &m.Thread, &m.N, &m.Created, &m.Files, &m.Done, &t.ID, &t.Card, &t.Ref, &t.Creating, &t.Follows, &t.Created)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, t, false, nil
	}
	if err != nil {
		return m, t, false, fmt.Errorf("look up an email: %w", err)
	}
	return m, t, true, nil
}

// identity is what is kept of an email: hashes and a date.
type identity struct {
	Key, MessageID, Sender string
	Answers                []string
	ArrivedAt              time.Time
}

// find is the thread the email answers, if its sender already wrote in it;
// known says that the email answers one of ours, whoever wrote it.
func (s *store) find(ctx context.Context, b mailbox, id identity) (threadID string, known bool, err error) {
	var theirs bool
	if len(id.Answers) == 0 {
		return "", false, nil
	}
	err = s.pool.QueryRow(ctx, sql(`SELECT t.id::text, EXISTS (SELECT 1 FROM {prefix}_messages w WHERE w.thread_id = t.id AND w.sender = $3) AS theirs
		FROM {prefix}_messages m JOIN {prefix}_threads t ON t.id = m.thread_id
		WHERE m.installation_id = $1 AND m.message_id = ANY ($2) ORDER BY theirs DESC, t.last_at DESC, t.id LIMIT 1`),
		b.Installation, id.Answers, id.Sender).Scan(&threadID, &theirs)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("look for the conversation: %w", err)
	}
	if !theirs {
		return "", true, nil
	}
	return threadID, true, nil
}

// add keeps an email before anything is made of it in Office: with its thread,
// or with a new one.
func (s *store) add(ctx context.Context, b mailbox, id identity, threadID, follows string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if threadID == "" {
			err := tx.QueryRow(ctx, sql(`INSERT INTO {prefix}_threads (installation_id, ref, follows) VALUES ($1, $2, $3) RETURNING id::text`),
				b.Installation, newRef(), follows).Scan(&threadID)
			if err != nil {
				return fmt.Errorf("keep a new conversation: %w", err)
			}
		}
		_, err := tx.Exec(ctx, sql(`INSERT INTO {prefix}_messages (installation_id, key, thread_id, message_id, sender, arrived_at, n)
			VALUES ($1, $2, $3, $4, $5, $6, (SELECT COALESCE(max(n), 0) + 1 FROM {prefix}_messages WHERE thread_id = $3))`),
			b.Installation, id.Key, threadID, id.MessageID, id.Sender, id.ArrivedAt)
		if err != nil {
			return fmt.Errorf("keep an email: %w", err)
		}
		if _, err = tx.Exec(ctx, sql(`UPDATE {prefix}_threads SET last_at = now() WHERE id = $1`), threadID); err != nil {
			return fmt.Errorf("keep an email: %w", err)
		}
		return nil
	})
}

const refLength = 10

// newRef finds a card again after an answer of Office was lost.
func newRef() string { return rand.Text()[:refLength] }

func (s *store) arrivedWithinAnHour(ctx context.Context, b mailbox, id identity) (n int, err error) {
	err = s.pool.QueryRow(ctx, sql(`SELECT count(*) FROM {prefix}_messages WHERE installation_id = $1 AND sender = $2 AND element = ''
		AND arrived_at > $3::timestamptz - interval '1 hour' AND arrived_at <= $3`), b.Installation, id.Sender, id.ArrivedAt).Scan(&n)
	return n, err
}

func (s *store) cardsToday(ctx context.Context, b mailbox) (n int, err error) {
	err = s.pool.QueryRow(ctx, sql(`SELECT count(*) FROM {prefix}_threads WHERE installation_id = $1 AND created_at > now() - interval '1 day'`), b.Installation).Scan(&n)
	return n, err
}

func (s *store) creating(ctx context.Context, t thread) error {
	_, err := s.exec(ctx, "note that a card is asked for", `UPDATE {prefix}_threads SET creating = true WHERE id = $1`, t.ID)
	return err
}

func (s *store) setCard(ctx context.Context, t thread, card string) error {
	_, err := s.exec(ctx, "keep the card", `UPDATE {prefix}_threads SET card_id = $2, creating = false, checked_at = now() WHERE id = $1`, t.ID, card)
	return err
}

// leaveCard has the thread go on, on a card to come.
func (s *store) leaveCard(ctx context.Context, t thread, m *message) (thread, error) {
	t.Card, t.Creating, t.Follows, t.Ref = "", false, followsEarlier, newRef()
	m.Files = nil
	return t, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql(`UPDATE {prefix}_threads SET card_id = '', creating = false, follows = $2, ref = $3 WHERE id = $1`), t.ID, t.Follows, t.Ref); err != nil {
			return fmt.Errorf("leave the card: %w", err)
		}
		if _, err := tx.Exec(ctx, sql(`UPDATE {prefix}_messages SET panel_bytes = 0 WHERE thread_id = $1`), t.ID); err != nil {
			return fmt.Errorf("leave the card: %w", err)
		}
		if _, err := tx.Exec(ctx, sql(`UPDATE {prefix}_messages SET files = '{}' WHERE installation_id = (SELECT installation_id FROM {prefix}_threads WHERE id = $1) AND key = $2`), t.ID, m.Key); err != nil {
			return fmt.Errorf("leave the card: %w", err)
		}
		return nil
	})
}

func (s *store) addFile(ctx context.Context, b mailbox, m *message, left string) error {
	m.Files = append(m.Files, left)
	_, err := s.exec(ctx, "note a file", `UPDATE {prefix}_messages SET files = $3 WHERE installation_id = $1 AND key = $2`, b.Installation, m.Key, m.Files)
	return err
}

// shown is an email that is in the panel of its thread's card.
type shown struct {
	Key   string
	Bytes int
	// Element is that of an answer of ours; an email's comes from its key.
	Element string
}

func (s shown) id() string {
	if s.Element != "" {
		return s.Element
	}
	return elementID(s.Key)
}

// panel are the thread's emails in the panel, the oldest first, but key; and
// how many are in none.
func (s *store) panel(ctx context.Context, t thread, key string) (in []shown, out int, err error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT key, panel_bytes, element FROM {prefix}_messages WHERE thread_id = $1 AND key <> $2 AND done ORDER BY n`), t.ID, key)
	if err != nil {
		return nil, 0, fmt.Errorf("read the conversation: %w", err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[shown])
	if err != nil {
		return nil, 0, fmt.Errorf("read the conversation: %w", err)
	}
	in = slices.DeleteFunc(all, func(m shown) bool { return m.Bytes == 0 })
	return in, len(all) - len(in), nil
}

// finish notes that the email is on its card, and which ones left the panel.
func (s *store) finish(ctx context.Context, b mailbox, m message, bytes int, left []string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql(`UPDATE {prefix}_messages SET panel_bytes = 0 WHERE installation_id = $1 AND key = ANY ($2)`), b.Installation, left); err != nil {
			return fmt.Errorf("note what left the panel: %w", err)
		}
		if _, err := tx.Exec(ctx, sql(`UPDATE {prefix}_messages SET done = true, panel_bytes = $3 WHERE installation_id = $1 AND key = $2`), b.Installation, m.Key, bytes); err != nil {
			return fmt.Errorf("note that an email is on its card: %w", err)
		}
		return nil
	})
}

// giveUp forgets a conversation that never had a card.
func (s *store) giveUp(ctx context.Context, b mailbox, m message) error {
	if err := s.finish(ctx, b, m, 0, nil); err != nil {
		return err
	}
	_, err := s.exec(ctx, "forget an email", `DELETE FROM {prefix}_threads WHERE id = $1 AND card_id = ''`, m.Thread)
	return err
}

func (s *store) toldToday(ctx context.Context, b mailbox) (told bool, err error) {
	err = s.pool.QueryRow(ctx, sql(`SELECT EXISTS (SELECT 1 FROM {prefix}_counts WHERE installation_id = $1 AND day = current_date AND told)`), b.Installation).Scan(&told)
	return told, err
}

func (s *store) count(ctx context.Context, b mailbox, reason string, told bool) error {
	_, err := s.exec(ctx, "count an email", `INSERT INTO {prefix}_counts AS c (installation_id, day, reason, n, told) VALUES ($1, current_date, $2, 1, $3)
		ON CONFLICT (installation_id, day, reason) DO UPDATE SET n = c.n + 1, told = c.told OR EXCLUDED.told`, b.Installation, reason, told)
	return err
}

// unchecked are some threads whose card was not looked for lately.
func (s *store) unchecked(ctx context.Context, b mailbox, limit int) ([]thread, error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT id::text, card_id FROM {prefix}_threads WHERE installation_id = $1 AND card_id <> ''
		AND checked_at < now() - make_interval(secs => CASE WHEN last_at > now() - make_interval(secs => $4) THEN $5::float8 ELSE $2::float8 END)
		ORDER BY checked_at LIMIT $3`), b.Installation, checkEvery.Seconds(), limit, recent.Seconds(), checkRecentEvery.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read the conversations to check: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (t thread, err error) { return t, row.Scan(&t.ID, &t.Card) })
}

// checked forgets the conversation of a card that is gone, once no answer waits
// for it: the card may come back.
func (s *store) checked(ctx context.Context, t thread, there bool) error {
	q := `UPDATE {prefix}_threads SET checked_at = now() WHERE id = $1`
	if !there {
		if tag, err := s.exec(ctx, "forget a conversation", `DELETE FROM {prefix}_threads WHERE id = $1 AND NOT EXISTS (
			SELECT 1 FROM {prefix}_answers WHERE thread_id = $1 AND state IN ('queued', 'opening', 'handing'))`, t.ID); err != nil || tag.RowsAffected() > 0 {
			return err
		}
	}
	_, err := s.exec(ctx, "check a conversation", q, t.ID)
	return err
}

// forgetOld drops what is past its time.
func (s *store) forgetOld(ctx context.Context, b mailbox) error {
	for _, old := range []struct {
		q    string
		kept time.Duration
	}{
		{`DELETE FROM {prefix}_seen WHERE installation_id = $1 AND at < now() - make_interval(secs => $2)`, mailinbox.Memory},
		{`DELETE FROM {prefix}_threads WHERE installation_id = $1 AND last_at < now() - make_interval(secs => $2)`, threadKept},
		{`DELETE FROM {prefix}_sends WHERE installation_id = $1 AND at < now() - make_interval(secs => $2)`, 24 * time.Hour},
		{`DELETE FROM {prefix}_counts WHERE installation_id = $1 AND day < (now() - make_interval(secs => $2))::date`, countsKept},
	} {
		if _, err := s.exec(ctx, "forget what is old", old.q, b.Installation, old.kept.Seconds()); err != nil {
			return err
		}
	}
	return nil
}
