package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

func TestTheServiceReadsByItself_Integration(t *testing.T) {
	pg, mail, smtp := openPostgres(t), newMailServer(t), newSMTPServer(t)
	db, err := openStore(pg)
	must(t, err)
	r := &rig{t: t, pg: pg, logs: &syncBuffer{}}
	x := newInbox(db, discard())
	x.port, x.lookupMX, x.smtpPorts, x.every = mail.port, noMX, smtp.ports, 20*time.Millisecond
	office := officeexttest.New(t, x, "extension.json", officeexttest.WithStore(pg))
	office.Answer("office_list_boards", func(json.RawMessage) (any, error) {
		return map[string]any{"boards": []map[string]any{{"kind": "TEAM", "teamId": supportTeam, "name": "Support"}}}, nil
	})
	office.Answer("office_list_items", func(json.RawMessage) (any, error) { return map[string]any{"items": []any{}}, nil })
	in := office.Install(answers())
	until(t, func() bool { return r.number(`SELECT count(*) FROM {prefix}_mailboxes WHERE uid_validity > 0`) == 1 })

	mail.arrive(letter{ID: "msg-1", Subject: "One"}.String())
	until(t, func() bool { return r.number(`SELECT count(*) FROM {prefix}_messages WHERE done`) == 1 })

	in.Off()
	mail.arrive(letter{ID: "msg-2", Subject: "Two"}.String())
	until(t, func() bool { return r.number(`SELECT count(*) FROM {prefix}_messages`) == 2 })
	in.On()
	until(t, func() bool {
		return len(office.Cards()) == 2 && r.number(`SELECT count(*) FROM {prefix}_messages WHERE done`) == 2
	})

	card := office.Cards()[0]
	card.Panel(app).Write(anaWrites, officeext.Put(answerID, toSend()))
	in.Event("app.changed", map[string]any{"id": card.ID, "app": app})
	until(t, func() bool { return card.Panel(app).Element(answerID)["status"] == "sent" })
	if n := len(smtp.sent()); n != 1 {
		t.Errorf("%d emails left", n)
	}
	in.Erase()
}

func until(t *testing.T, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !done() {
		select {
		case <-ctx.Done():
			t.Fatal("waited 20 seconds")
		case <-tick.C:
		}
	}
}

func (r *rig) titles() []string {
	out := []string{}
	for _, c := range r.office.Cards() {
		out = append(out, c.Title())
	}
	return out
}

func TestOfficeDownLosesNothingAndKeepsTheOrder_Integration(t *testing.T) {
	r := installed(t)
	r.office.Down()
	r.mail.arrive(letter{ID: "msg-1", Subject: "One", Files: []attached{{Name: "offer.pdf", Type: "application/pdf", Data: pdf(100)}}}.String(), letter{ID: "msg-2", Subject: "Two"}.String())
	for range mailTries {
		if reason := r.tryRead(); reason != officeFails {
			t.Fatalf("read: %q", reason)
		}
	}
	r.office.Up()
	r.read()
	r.read()
	if got := r.titles(); !slices.Equal(got, []string{"One", "Two"}) {
		t.Errorf("%q", got)
	}
}

// mailTries is over the 5 tries after which the mail library gives an email up.
const mailTries = 7

func TestTheMailServerDownLosesNothingAndIsSaidOnce_Integration(t *testing.T) {
	r := installed(t)
	r.mail.set(func() { r.mail.down = true })
	r.mail.arrive(letter{ID: "msg-1", Subject: "One"}.String())
	if reason := r.tryRead(); reason != unreachable {
		t.Fatalf("read: %q", reason)
	}
	r.cards(0)
	r.sql(`UPDATE {prefix}_mailboxes SET failing_since = now() - make_interval(secs => $1)`, tellAfter.Seconds()+1)
	r.tryRead()
	r.tryRead()
	if c := r.cards(1)[0]; c.Title() != "The shared inbox is not read" || !strings.Contains(c.Description(), "No email is lost") {
		t.Errorf("%q %q", c.Title(), c.Description())
	}
	r.mail.set(func() { r.mail.down = false })
	r.read()
	if got := r.titles(); !slices.Equal(got[1:], []string{"One"}) {
		t.Errorf("%q", got)
	}
	if n := r.number(`SELECT count(*) FROM {prefix}_mailboxes WHERE failing_since IS NULL AND told_at IS NULL`); n != 1 {
		t.Error("the next outage would not be said")
	}
}

func TestAChangedPassword_Integration(t *testing.T) {
	r := newRig(t)
	other := r.mail.account("team@acme.test", "before")
	r.smtp.set(func() { r.smtp.accounts["team@acme.test"] = "before" })
	settings := func(pw any) map[string]any {
		return answers(func(s map[string]any) { s["address"], s["password"] = "team@acme.test", pw })
	}
	r.in = r.office.Install(settings("before"))
	r.read()
	r.mail.box = other
	// The provider has another password from now on: the service holds an old one.
	if a := r.in.Configure(settings("no longer")); !a.OK {
		t.Fatalf("%+v", a.Problem)
	}
	r.mail.arrive(letter{ID: "msg-1", Subject: "One"}.String())
	if reason := r.tryRead(); reason != loginRefused {
		t.Fatalf("read: %q", reason)
	}
	r.sql(`UPDATE {prefix}_mailboxes SET failing_since = now() - make_interval(secs => $1)`, tellRefusedAfter.Seconds()+1)
	r.tryRead()
	if d := r.cards(1)[0].Description(); !strings.Contains(d, "refused this address and this password") {
		t.Errorf("%q", d)
	}
	r.in.Configure(settings("before"))
	r.read()
	if got := r.titles(); len(got) != 2 || got[1] != "One" {
		t.Errorf("%q", got)
	}
}

func TestAnotherFolderStartsFromItsNextEmail_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "One"})
	place := func() int { return r.number(`SELECT last_uid::int FROM {prefix}_mailboxes`) }
	before := place()
	r.in.Configure(answers())
	if place() != before || before == 0 {
		t.Errorf("the same settings moved the place from %d to %d", before, place())
	}
	r.in.Configure(answers(func(s map[string]any) { s["folder"] = "Support" }))
	if place() != 0 {
		t.Error("another folder keeps the place of the first")
	}
	r.read()
	r.cards(1)
}

func TestALostAnswerDoublesNothing_Integration(t *testing.T) {
	for _, tool := range []string{"office_create_item", "office_app_apply_ops"} {
		t.Run(tool, func(t *testing.T) {
			r := installed(t)
			r.office.LoseAnswer(tool)
			r.mail.arrive(letter{ID: "msg-1", Subject: "One"}.String(), letter{ID: "msg-2", Subject: "Re: One", InReplyTo: "msg-1"}.String())
			if reason := r.tryRead(); reason != officeFails {
				t.Fatalf("read: %q", reason)
			}
			r.read()
			shown, _ := emails(t, r.cards(1)[0])
			if len(shown) != 2 || shown[0].Type != typeFirst || shown[1].Type != typeMessage {
				t.Errorf("the card holds %d emails", len(shown))
			}
		})
	}
}

func TestAStopBetweenTwoFilesGoesOnFromTheSecond_Integration(t *testing.T) {
	r := installed(t)
	r.mail.arrive(letter{ID: "msg-1", Subject: "Files", Files: []attached{
		{Name: "a.pdf", Type: "application/pdf", Data: pdf(100)}, {Name: "b.pdf", Type: "application/pdf", Data: pdf(4_000_000)},
	}}.String())
	r.office.Answer("office_start_item_file", func(json.RawMessage) (any, error) { return nil, errors.New("rate_limited: 60 an hour") })
	r.tryRead()
	if f := r.cards(1)[0].Files(); len(f) != 1 {
		t.Fatalf("%d files", len(f))
	}
	names := []string{}
	r.office.Answer("office_start_item_file", func(raw json.RawMessage) (any, error) {
		names = append(names, string(raw))
		return nil, errors.New("too_large: no")
	})
	r.read()
	if f := r.cards(1)[0].Files(); len(f) != 1 || len(names) != 1 || !strings.Contains(names[0], "b.pdf") {
		t.Errorf("%d files, then %q", len(f), names)
	}
}

func TestOneEmailOfficeRefusesHoldsBackNoOther_Integration(t *testing.T) {
	r := installed(t)
	refusal := "internal error"
	r.office.Answer("office_app_apply_ops", func(raw json.RawMessage) (any, error) {
		if strings.Contains(string(raw), "poison") {
			return nil, errors.New(refusal)
		}
		return map[string]any{"version": 1}, nil
	})
	r.mail.arrive(letter{ID: "msg-1", Subject: "poison"}.String(), letter{ID: "msg-2", Subject: "Next"}.String())
	r.tryRead()
	r.tryRead()
	r.cards(1)
	r.sql(`UPDATE {prefix}_messages SET created_at = created_at - make_interval(secs => $1)`, hopeless.Seconds()+1)
	r.read()
	if got := r.titles(); !slices.Equal(got, []string{"poison", "Some emails of today made no card", "Next"}) || r.counted(countFailed) != 1 {
		t.Errorf("%q", got)
	}

	refusal = "text_too_long: subject"
	r.receive(letter{ID: "msg-3", Subject: "poison again"})
	if n := r.counted(countFailed); n != 2 {
		t.Errorf("%d counted: a refusal of what the email holds waits for nothing", n)
	}
}

func TestTwoInstancesNeverReadTogether_Integration(t *testing.T) {
	r := installed(t)
	db, err := openStore(r.pg)
	must(t, err)
	second := newInbox(db, discard())
	second.port = r.mail.port
	in := r.installation()

	r.mail.arrive(letter{ID: "msg-1", Subject: "One"}.String())
	inside, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.mail.set(func() { r.mail.gate = func() { once.Do(func() { close(inside) }); <-goOn } })
	first := make(chan string, 1)
	go func() { reason, _ := r.inbox.read(t.Context(), in); first <- reason }()
	<-inside
	if reason, _ := second.read(t.Context(), in); reason != leaseLost {
		t.Errorf("the second reads too: %q", reason)
	}
	// The first stops answering: its share of time ends, and the second goes on.
	r.sql(`UPDATE {prefix}_mailboxes SET lease_until = now() - interval '1 second'`)
	done := make(chan string, 1)
	go func() { reason, _ := second.read(t.Context(), in); done <- reason }()
	until(t, func() bool { return r.number(`SELECT count(*) FROM {prefix}_mailboxes WHERE lease_until > now()`) == 1 })
	close(goOn)
	<-first
	<-done
	r.read()
	r.cards(1)
}

func TestASettingThatChangesStopsTheReading_Integration(t *testing.T) {
	r := installed(t)
	in := r.installation()
	r.mail.arrive(letter{ID: "msg-1", Subject: "One"}.String())
	inside, goOn := make(chan struct{}), make(chan struct{})
	r.mail.set(func() { r.mail.gate = func() { close(inside); <-goOn } })
	first := make(chan string, 1)
	go func() { reason, _ := r.inbox.read(t.Context(), in); first <- reason }()
	<-inside
	r.in.Configure(answers(func(s map[string]any) { s["folder"] = "Support" }))
	r.mail.set(func() { r.mail.gate = nil })
	close(goOn)
	if reason := <-first; reason != leaseLost {
		t.Errorf("the reading of the old folder ends with %q", reason)
	}
	if n := r.number(`SELECT last_uid::int FROM {prefix}_mailboxes`); n != 0 {
		t.Errorf("the old folder's place, %d, is kept for the new one", n)
	}
}

func TestTheContentsInMemoryAreTwoAtMost_Integration(t *testing.T) {
	r := installed(t)
	in := r.installation()
	for range maxInHand {
		r.inbox.inHand <- struct{}{}
	}
	asked := make(chan struct{}, 1)
	r.mail.set(func() { r.mail.gate = func() { asked <- struct{}{} } })
	r.mail.arrive(letter{ID: "msg-1", Subject: "One"}.String())
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	r.inbox.read(ctx, in)
	select {
	case <-asked:
		t.Error("a third content was fetched")
	default:
	}
	<-r.inbox.inHand
	r.read()
	r.cards(1)
	if n := len(r.inbox.inHand); n != maxInHand-1 {
		t.Errorf("%d places are held after the reading", n)
	}
}

var _ officeext.Worker = (*inbox)(nil)
