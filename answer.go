package main

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	// maxAnswer is an answer's text, in characters. The app keeps a longer
	// draft, so that nothing typed is lost.
	maxAnswer = 20_000
	// The most answers one mailbox sends: a hijacked account is no spam gun.
	maxAnswersAnHour = 50
	maxAnswersADay   = 200
	// giveUpAfter is how long an answer waits for a server that does not take
	// it: the last start leaves it the time to end before 15 hours.
	giveUpAfter = 15*time.Hour - 10*time.Minute
)

// The status of an answer in the panel. A person's Send writes toSend, and the
// service all that follows.
const (
	statusDraft   = "draft"
	statusToSend  = "to_send"
	statusSending = "sending"
	statusSent    = "sent"
	statusFailed  = "failed"
)

// Why an answer is a draft again, waits, or was not sent. The panel has the
// words.
const (
	reasonAgent       = "agent"
	reasonChanged     = "changed"
	reasonAddress     = "address"
	reasonNoAddress   = "no_address"
	reasonEmpty       = "empty"
	reasonTooLong     = "too_long"
	reasonHour        = "hour"
	reasonDay         = "day"
	reasonLogin       = "login"
	reasonCertificate = "certificate"
	reasonRecipient   = "recipient"
	reasonRefused     = "refused"
	reasonUnreachable = "unreachable"
	reasonWaiting     = "waiting"
	reasonLate        = "late"
	reasonUnknown     = "unknown"
	reasonSettings    = "settings"
	reasonVersion     = "version"
)

// answer is what a team writes back. To is the address the person saw: the
// service sends to the one it finds itself, and only when they are the same.
type answer struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	To     string `json:"to"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	At     string `json:"at,omitempty"`
	// Tries is how many sendings of it ended: each is asked for once.
	Tries  int  `json:"tries,omitempty"`
	N      int  `json:"n,omitempty"`
	NoCopy bool `json:"noCopy,omitempty"`
}

// approved stands for the text and who gets it, as a person sent them.
func (b mailbox) approved(a answer) string {
	return b.hash("answer\n" + strings.ToLower(a.To) + "\n" + a.Text)
}

// answerIDRe is an identifier made by the panel, which says nothing.
var answerIDRe = regexp.MustCompile(`^a-[0-9a-f]{32}$`)

// mayAnswer is false for an installation of 1.0.0, whose administrator has
// accepted reading only.
func mayAnswer(in officeext.Installation) bool { return in.Version != "1.0.0" }

// Event is a change of the panel, which is read again whole: an earlier event
// may never have come.
func (x *inbox) Event(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	if e.Name != "app.changed" || e.Data.App != app {
		return nil
	}
	t, ok, err := x.db.threadOf(ctx, in.ID, e.Data.ID)
	if err != nil || !ok {
		return err
	}
	box, err := x.db.mailbox(ctx, in.ID)
	if err != nil {
		return err
	}
	err = x.settleCard(ctx, in, box, t, func(id string) time.Time {
		if slices.Contains(e.Data.Elements, id) {
			return e.OccurredAt
		}
		return time.Time{}
	})
	if codeOf(err) == "not_found" {
		return nil
	}
	return err
}

// settleCard has every answer of a card say what is true of it, and takes those
// a person asked to send. changed is when an element was, if that is known.
func (x *inbox) settleCard(ctx context.Context, in officeext.Installation, box mailbox, t thread, changed func(id string) time.Time) error {
	h := fnv.New32()
	_, _ = h.Write([]byte(t.Card))
	lock := &x.cards[h.Sum32()%uint32(len(x.cards))]
	lock.Lock()
	defer lock.Unlock()

	st, err := in.Office.State(ctx, t.Card, app)
	if err != nil {
		return err
	}
	rows, err := x.db.answers(ctx, in.ID, t.Card)
	if err != nil {
		return err
	}
	c := &conversation{inbox: x, in: in, box: box, thread: t, state: st, rows: rows, changed: changed}
	var ops []officeext.Op
	for id, raw := range st.Elements {
		a, ok := answerOf(raw)
		if !ok {
			continue
		}
		fields, err := c.settle(ctx, id, a)
		if err != nil {
			return err
		}
		if fields != nil {
			ops = append(ops, officeext.Patch(id, fields))
		}
	}
	for some := range slices.Chunk(ops, maxOps) {
		if _, err := in.Office.Apply(ctx, t.Card, app, some...); err != nil {
			return err
		}
	}
	return nil
}

func answerOf(raw json.RawMessage) (answer, bool) {
	var a answer
	if json.Unmarshal(raw, &a) != nil || a.Type != typeAnswer {
		return a, false
	}
	return a, true
}

// conversation is a card's panel, with what the service knows of it.
type conversation struct {
	*inbox
	in      officeext.Installation
	box     mailbox
	thread  thread
	state   officeext.AppState
	rows    map[string]sending
	changed func(id string) time.Time
}

// stands says that the answer is still what a person asked to send.
func (c *conversation) stands(id string, row sending) (answer, bool) {
	a, ok := answerOf(c.state.Elements[id])
	if !ok || c.box.approved(a) != row.Approved {
		return a, false
	}
	switch c.state.Writers[id].Kind {
	case officeext.WriterPerson:
		return a, a.Status == statusToSend && a.Tries == row.Tries
	case officeext.WriterExtension:
		return a, a.Status == statusSending
	}
	return a, false
}

// settle answers what to change in an answer for it to be true, nil for nothing.
func (c *conversation) settle(ctx context.Context, id string, a answer) (map[string]any, error) {
	row, known := c.rows[id]
	kind := c.state.Writers[id].Kind
	asked := kind == officeext.WriterPerson && a.Status == statusToSend
	same := c.box.approved(a) == row.Approved
	if known {
		_, stands := c.stands(id, row)
		switch row.State {
		case stateQueued:
			if stands {
				return row.shown(a, same), nil
			}
			if ours, err := c.db.idle(ctx, row); err != nil || !ours {
				return nil, err
			}
		case stateOpening:
			// Who sends it reads it again before it leaves, and settles it.
			if !stands {
				return nil, nil
			}
			return row.shown(a, same), nil
		case stateHanding, stateSent:
			return row.shown(a, same), nil
		case stateFailed:
			if same && !(asked && a.Tries == row.Tries) {
				return row.shown(a, same), nil
			}
		}
	}
	switch {
	case asked && answerIDRe.MatchString(id) && (!known || a.Tries == row.Tries):
		return c.ask(ctx, id, a)
	case kind == officeext.WriterPerson && a.Status == statusDraft:
		return nil, nil
	case kind == officeext.WriterExtension && a.Status == statusSending && !known:
		return map[string]any{"status": statusFailed, "reason": reasonUnknown, "tries": a.Tries + 1}, nil
	case kind == officeext.WriterExtension && a.Status != statusSending && a.Status != statusToSend:
		return nil, nil
	}
	reason := reasonChanged
	if kind != officeext.WriterPerson && kind != officeext.WriterExtension {
		reason = reasonAgent
	}
	if a.Status == statusDraft && a.Reason == reason {
		return nil, nil
	}
	return map[string]any{"status": statusDraft, "reason": reason, "tries": row.Tries}, nil
}

// ask takes an answer a person sent, or says why it cannot leave.
func (c *conversation) ask(ctx context.Context, id string, a answer) (map[string]any, error) {
	row := sending{Card: c.thread.Card, Element: id, Thread: c.thread.ID, Approved: c.box.approved(a), State: stateQueued, Tries: a.Tries, Asked: c.askedAt(id, a)}
	reason, err := c.refusal(ctx, a, row.Asked)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		row.State, row.Reason = stateFailed, reason
		row.Tries++
	}
	if ours, err := c.db.ask(ctx, c.in.ID, row, a.Tries); err != nil || !ours {
		return nil, err
	}
	if row.State == stateQueued {
		c.sendSoon()
	}
	return row.shown(a, true), nil
}

// askedAt is when the person chose Send: as Office saw it, else as the panel
// wrote it.
func (c *conversation) askedAt(id string, a answer) time.Time {
	at := time.Time{}
	if c.changed != nil {
		at = c.changed(id)
	}
	if at.IsZero() {
		at, _ = time.Parse(time.RFC3339, a.At)
	}
	if now := time.Now(); at.IsZero() || at.After(now) {
		return now
	}
	return at
}

func (c *conversation) refusal(ctx context.Context, a answer, asked time.Time) (string, error) {
	switch {
	case !mayAnswer(c.in):
		return reasonVersion, nil
	case c.box.SMTP == "":
		return reasonSettings, nil
	case strings.TrimSpace(plain(a.Text)) == "":
		return reasonEmpty, nil
	case utf8.RuneCountInString(a.Text) > maxAnswer:
		return reasonTooLong, nil
	case time.Since(asked) > giveUpAfter:
		return reasonLate, nil
	}
	l, err := c.letter(ctx)
	switch {
	case err != nil:
		return "", err
	case l.To.Address == "":
		return reasonNoAddress, nil
	case !strings.EqualFold(l.To.Address, a.To):
		return reasonAddress, nil
	}
	return "", nil
}

// letter is an answer to the last email of the conversation, less its text. To
// is empty when nobody can be written to. Only what this service wrote in the
// panel counts, and what its own table knows.
func (c *conversation) letter(ctx context.Context) (letterOut, error) {
	s, err := readSettings(c.in.Settings)
	if err != nil {
		return letterOut{}, err
	}
	known, err := c.db.letters(ctx, c.thread)
	if err != nil {
		return letterOut{}, err
	}
	l := letterOut{From: s.Address}
	type said struct {
		n  int
		id string
	}
	var ids []said
	last := 0
	for id, raw := range c.state.Elements {
		k, ok := known[id]
		if !ok || c.state.Writers[id].Kind != officeext.WriterExtension {
			continue
		}
		if row := c.rows[id]; row.State == stateSent {
			if own := c.box.messageID(c.thread.Card, id, row.Approved, s.Address); c.box.hash(own) == k.MessageID {
				ids = append(ids, said{k.N, own})
			}
			continue
		}
		var e element
		if json.Unmarshal(raw, &e) != nil || e.Type != typeFirst && e.Type != typeMessage || c.box.hash(strings.ToLower(e.From.Address)) != k.Sender {
			continue
		}
		own := e.MessageID != "" && c.box.hash(e.MessageID) == k.MessageID
		if own {
			ids = append(ids, said{k.N, e.MessageID})
		}
		if k.N <= last {
			continue
		}
		last = k.N
		l.Subject, l.InReplyTo, l.To = e.Subject, "", recipient(e, s.Address)
		if own {
			l.InReplyTo = e.MessageID
		}
	}
	slices.SortFunc(ids, func(a, b said) int { return a.n - b.n })
	for _, i := range ids {
		l.References = append(l.References, i.id)
	}
	return l, nil
}

// recipient is where the email asks to be answered, empty when that is no
// address, or the team's own. A name goes only with the address it came with.
func recipient(e element, team string) mail.Address {
	to := mail.Address{Name: e.From.Name, Address: e.From.Address}
	if e.ReplyTo != "" {
		to = mail.Address{Address: e.ReplyTo}
	}
	a, err := mail.ParseAddress(to.Address)
	if err != nil || a.Address != to.Address || len(to.Address) > maxAddress || strings.EqualFold(to.Address, team) ||
		strings.ContainsFunc(to.Address, func(r rune) bool { return r > unicode.MaxASCII || r <= ' ' || r == '<' || r == '>' }) {
		return mail.Address{}
	}
	return to
}

// messageID is always the same for one text of one answer: a mailbox that gets
// it twice can tell.
func (b mailbox) messageID(card, element, approved, from string) string {
	return fmt.Sprintf("%s@%s", b.hash("message\n" + card + "\n" + element + "\n" + approved)[:40], strings.ToLower(from[strings.LastIndex(from, "@")+1:]))
}
