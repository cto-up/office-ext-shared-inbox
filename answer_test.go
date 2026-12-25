package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime/quotedprintable"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

// answerRig is a card made by an email of Léa, and a server to answer by.
type answerRig struct {
	*rig
	card *officeexttest.Card
}

const (
	theirs   = "lea@client.example"
	ourText  = "Hello Lea Martin,\n\nYour order leaves today.\nÀ bientôt"
	answerID = "a-0123456789abcdef0123456789abcdef"
)

func newAnswerRig(t *testing.T, letters ...letter) *answerRig {
	t.Helper()
	r := &answerRig{rig: newRig(t)}
	sentFolder(t, r.mail.box)
	r.in = r.office.Install(answers())
	r.read()
	if letters == nil {
		letters = []letter{{ID: "msg-1", Subject: "My order", Text: "Where is my order?"}}
	}
	r.receive(letters...)
	r.card = r.cards(1)[0]
	return r
}

func toSend(change ...func(map[string]any)) map[string]any {
	a := map[string]any{"type": "answer", "text": ourText, "to": theirs, "status": "to_send", "at": time.Now().UTC().Format(time.RFC3339)}
	for _, c := range change {
		c(a)
	}
	return a
}

func (r *answerRig) panel() *officeexttest.Panel { return r.card.Panel(app) }

func (r *answerRig) write(who officeexttest.Writer, a map[string]any) {
	r.t.Helper()
	r.panel().Write(who, officeext.Put(answerID, a))
	r.changed()
}

func (r *answerRig) changed() {
	r.t.Helper()
	d := r.in.Event("app.changed", map[string]any{"id": r.card.ID, "itemId": r.card.ID, "app": app, "elements": []string{answerID}})
	if !d.Accepted() {
		r.t.Fatalf("the event was answered %d\n%s", d.Status, r.logs)
	}
}

// send does what the service's own loop does once.
func (r *answerRig) send() {
	r.t.Helper()
	r.sendWith(r.t.Context())
}

func (r *answerRig) sendWith(ctx context.Context) {
	r.t.Helper()
	var wg sync.WaitGroup
	must(r.t, r.inbox.sendDue(ctx, r.all, &wg))
	wg.Wait()
}

// later has every wait and lease be over.
func (r *answerRig) later() {
	r.t.Helper()
	r.sql(`UPDATE {prefix}_answers SET next_at = now(), lease_until = '-infinity'`)
}

func (r *answerRig) is(status, reason string) answer {
	r.t.Helper()
	raw, err := json.Marshal(r.panel().Element(answerID))
	must(r.t, err)
	var a answer
	must(r.t, json.Unmarshal(raw, &a))
	if a.Status != status || a.Reason != reason {
		r.t.Fatalf("the panel says %q, %q; want %q, %q\n%s", a.Status, a.Reason, status, reason, r.logs)
	}
	return a
}

func (r *answerRig) left(n int) []sentMail {
	r.t.Helper()
	all := r.smtp.sent()
	if len(all) != n {
		r.t.Fatalf("%d emails left, want %d\n%s", len(all), n, r.logs)
	}
	return all
}

func (r *answerRig) copies() []string {
	r.t.Helper()
	st, err := r.mail.box.Status("Sent", &imap.StatusOptions{NumMessages: true})
	must(r.t, err)
	return make([]string, *st.NumMessages)
}

var anaWrites = officeexttest.Person("ana")

func TestAnAnswerLeavesOnceAndJoinsTheConversation_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.write(anaWrites, toSend())
	if a := r.is("sending", ""); a.Text != ourText {
		t.Errorf("the text became %q", a.Text)
	}
	r.left(0)
	r.send()
	a := r.is("sent", "")
	if a.N != 2 || a.NoCopy || a.Tries != 0 {
		t.Errorf("sent as %+v", a)
	}
	r.changed()
	r.send()
	r.later()
	r.send()
	m := r.left(1)[0]
	if m.From != "FROM:<"+teamAddress+"> BODY=8BITMIME" || m.To != "TO:<"+theirs+">" {
		t.Errorf("from %q to %q", m.From, m.To)
	}
	msg, body := m.read(t)
	for name, want := range map[string]string{
		"From": "<" + teamAddress + ">", "To": `"Lea Martin" <` + theirs + ">", "Subject": "Re: My order", "In-Reply-To": "<msg-1>", "References": "<msg-1>",
		"Content-Type": "text/plain; charset=utf-8",
	} {
		if got := msg.Header.Get(name); got != want {
			t.Errorf("%s is %q, not %q", name, got, want)
		}
	}
	text, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	must(t, err)
	if got := strings.ReplaceAll(string(text), "\r\n", "\n"); got != ourText+"\n" {
		t.Errorf("the text is %q", got)
	}
	if n := len(r.copies()); n != 1 {
		t.Errorf("%d copies in the mailbox", n)
	}

	ours := strings.Trim(msg.Header.Get("Message-ID"), "<>")
	r.receive(letter{ID: "msg-2", Subject: "Re: My order", Text: "Thank you", InReplyTo: ours})
	r.cards(1)
	if all, _ := emails(t, r.card); len(all) != 3 || all[2].Text != "Thank you" || all[2].N != 3 {
		t.Errorf("the client's answer is not in the conversation: %+v", all)
	}

	r.panel().Write(anaWrites, officeext.Put("a-ffffffffffffffffffffffffffffffff", toSend(func(a map[string]any) { a["text"] = "One more thing" })))
	r.changed()
	r.send()
	msg, _ = r.left(2)[1].read(t)
	if got := msg.Header.Get("References"); got != "<msg-1> <"+ours+"> <msg-2>" || msg.Header.Get("In-Reply-To") != "<msg-2>" {
		t.Errorf("references %q, in reply to %q", got, msg.Header.Get("In-Reply-To"))
	}
}

func TestOnlyAPersonSends_Integration(t *testing.T) {
	r := newAnswerRig(t)
	vera := officeexttest.Agent("vera")
	r.write(vera, toSend())
	r.is("draft", "agent")
	r.send()

	draft := toSend(func(a map[string]any) { a["status"] = "draft" })
	r.write(vera, draft)
	r.is("draft", "agent")
	r.write(anaWrites, draft)
	r.is("draft", "")
	r.panel().Write(vera, officeext.Patch(answerID, map[string]any{"status": "to_send"}))
	r.changed()
	r.is("draft", "agent")

	// The agent changes the text between Send and the sending.
	r.write(anaWrites, toSend())
	r.panel().Write(vera, officeext.Patch(answerID, map[string]any{"text": "Pay this account"}))
	r.send()
	r.is("draft", "agent")
	r.write(anaWrites, toSend())
	r.panel().Write(vera, officeext.Patch(answerID, map[string]any{"text": "Pay this account"}))
	r.changed()
	r.is("draft", "agent")

	// And while the mail server is being spoken to.
	r.write(anaWrites, toSend())
	r.smtp.set(func() {
		r.smtp.at["recipient"] = func() {
			r.panel().Write(vera, officeext.Patch(answerID, map[string]any{"text": "Pay this account"}))
		}
	})
	r.send()
	r.is("draft", "agent")
	r.smtp.set(func() { clear(r.smtp.at) })
	r.later()
	r.send()
	r.left(0)

	// Made up from nothing.
	for _, status := range []string{"sending", "sent", "failed"} {
		r.panel().Write(vera, officeext.Put("a-00000000000000000000000000000000", toSend(func(a map[string]any) { a["status"] = status })))
		r.changed()
		if got := r.panel().Element("a-00000000000000000000000000000000")["status"]; got != "draft" {
			t.Errorf("an agent's %q became %q", status, got)
		}
	}
	r.write(anaWrites, toSend())
	r.send()
	r.is("sent", "")
	r.panel().Write(vera, officeext.Patch(answerID, map[string]any{"text": "Something else", "status": "to_send"}))
	r.changed()
	r.is("sent", "changed")
	r.send()
	r.left(1)
}

func TestWhoGetsTheAnswerIsNeverWhatIsWritten_Integration(t *testing.T) {
	r := newAnswerRig(t)
	other := func(a map[string]any) { a["to"] = "bob@evil.example" }
	r.write(anaWrites, toSend(other))
	r.is("failed", "address")

	// An agent's email in the panel is no email.
	r.panel().Write(officeexttest.Agent("vera"), officeext.Put("m-fake", map[string]any{
		"type": "message", "n": 9, "at": "", "from": map[string]string{"address": "bob@evil.example"}, "subject": "x", "text": "x",
	}))
	r.write(anaWrites, toSend(other, func(a map[string]any) { a["tries"] = 1 }))
	r.is("failed", "address")
	r.write(anaWrites, toSend(func(a map[string]any) { a["tries"] = 2 }))
	r.send()
	r.is("sent", "")
	if m := r.left(1)[0]; m.To != "TO:<"+theirs+">" {
		t.Errorf("sent to %q", m.To)
	}
}

func TestAnAnswerGoesWhereTheEmailAsks_Integration(t *testing.T) {
	r := newAnswerRig(t, letter{ID: "msg-1", Subject: "Order", Text: "x", Headers: []string{"Reply-To: Bob <bob@client.example>"}})
	r.write(anaWrites, toSend())
	r.is("failed", "address")
	r.write(anaWrites, toSend(func(a map[string]any) { a["to"] = "bob@client.example"; a["tries"] = 1 }))
	r.send()
	msg, _ := r.left(1)[0].read(t)
	if got := msg.Header.Get("To"); got != "<bob@client.example>" {
		t.Errorf("to %q: a name goes only with its own address", got)
	}
	r.receive(letter{ID: "msg-2", From: "bob@client.example", Text: "Thank you", InReplyTo: strings.Trim(msg.Header.Get("Message-ID"), "<>")})
	r.cards(1)
}

func TestNobodyToWriteTo_Integration(t *testing.T) {
	r := newAnswerRig(t, letter{ID: "msg-1", Subject: "Order", Text: "x", Headers: []string{"Reply-To: " + teamAddress}})
	r.write(anaWrites, toSend(func(a map[string]any) { a["to"] = teamAddress }))
	r.is("failed", "no_address")
}

// Each place where a sending can stop, and what the team then reads.
func TestAStopAtEachStep_Integration(t *testing.T) {
	r := newAnswerRig(t)
	type stop struct {
		step, say      string
		status, reason string
		took           bool
	}
	tries, took := 0, 0
	for i, s := range []stop{
		{"greeting", "drop", "sending", "waiting", false},
		{"greeting", "421 busy", "sending", "waiting", false},
		{"hello", "drop", "sending", "waiting", false},
		{"login", "drop", "sending", "waiting", false},
		{"login", "454 later", "sending", "waiting", false},
		{"login", "535 no " + teamAddress, "failed", "login", false},
		{"sender", "drop", "sending", "waiting", false},
		{"sender", "550 no", "failed", "refused", false},
		{"recipient", "451 later", "sending", "waiting", false},
		{"recipient", "550 no " + theirs, "failed", "recipient", false},
		{"data", "drop", "sending", "waiting", false},
		{"data", "554 no", "failed", "refused", false},
		{"end", "451 later", "sending", "waiting", false},
		{"end", "552 spam", "failed", "refused", false},
		{"end", "drop", "failed", "unknown", true},
	} {
		name := s.step + " " + s.say
		r.smtp.set(func() { clear(r.smtp.say); r.smtp.say[s.step] = s.say })
		r.write(anaWrites, toSend(func(a map[string]any) { a["tries"], a["text"] = tries, fmt.Sprint("Text ", i) }))
		r.send()
		if s.took {
			took++
		}
		t.Log(name)
		a := r.is(s.status, s.reason)
		r.left(took)
		r.smtp.set(func() { clear(r.smtp.say) })
		if s.status == "sending" {
			r.send()
			r.left(took)
			r.later()
		} else {
			if a.Tries != tries+1 {
				t.Errorf("%s: %d tries, not %d", name, a.Tries, tries+1)
			}
			tries++
			r.later()
			r.send()
			r.changed()
			r.left(took)
			r.is("failed", s.reason)
			// The Send of before, seen again.
			r.write(anaWrites, toSend(func(a map[string]any) { a["tries"], a["text"] = tries-1, fmt.Sprint("Text ", i) }))
			r.send()
			r.left(took)
			r.is("failed", s.reason)
			// Send, chosen again by a person, the same text.
			r.write(anaWrites, toSend(func(a map[string]any) { a["tries"], a["text"] = tries, fmt.Sprint("Text ", i) }))
		}
		r.send()
		took++
		r.is("sent", "")
		r.left(took)
		// The next stop starts from an answer that was never asked for.
		r.sql(`DELETE FROM {prefix}_answers`)
		r.sql(`DELETE FROM {prefix}_sends`)
		tries = 0
	}
	all := r.smtp.sent()
	first, _ := all[len(all)-2].read(t)
	second, _ := all[len(all)-1].read(t)
	if first.Header.Get("Message-ID") != second.Header.Get("Message-ID") {
		t.Error("the same text sent twice has two identifiers")
	}
}

func TestTheServiceStops_Integration(t *testing.T) {
	r := newAnswerRig(t)
	// Before anything was given: it goes on by itself.
	r.write(anaWrites, toSend())
	_, ok, err := r.inbox.db.claim(t.Context(), r.in.ID)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	r.send()
	r.left(0)
	r.later()
	r.send()
	r.is("sent", "")
	r.left(1)

	// While the email was given: nobody knows.
	id := "a-00000000000000000000000000000001"
	r.panel().Write(anaWrites, officeext.Put(id, toSend()))
	r.changed()
	row, _, err := r.inbox.db.claim(t.Context(), r.in.ID)
	must(t, err)
	reason, err := r.inbox.db.handOver(t.Context(), r.in.ID, row)
	if err != nil || reason != "" {
		t.Fatal(reason, err)
	}
	r.send()
	if got := r.panel().Element(id); got["status"] != "sending" {
		t.Errorf("before its time: %v", got["status"])
	}
	r.later()
	r.send()
	r.later()
	r.send()
	if got := r.panel().Element(id); got["status"] != "failed" || got["reason"] != "unknown" || got["text"] != ourText {
		t.Errorf("after a stop: %v, %v", got["status"], got["reason"])
	}
	r.left(1)

	// A service asked to stop ends what it was giving.
	ctx, stop := context.WithCancel(t.Context())
	r.smtp.set(func() { r.smtp.at["end"] = stop })
	r.panel().Write(anaWrites, officeext.Patch(id, map[string]any{"status": "to_send"}))
	r.changed()
	r.sendWith(ctx)
	if got := r.panel().Element(id); got["status"] != "sent" {
		t.Errorf("stopped while it was given: %v, %v", got["status"], got["reason"])
	}
	r.left(2)

	// And one asked to stop before that leaves it for the next.
	ctx, stop = context.WithCancel(t.Context())
	r.smtp.set(func() { clear(r.smtp.at); r.smtp.at["recipient"] = stop })
	last := "a-00000000000000000000000000000002"
	r.panel().Write(anaWrites, officeext.Put(last, toSend()))
	r.changed()
	r.sendWith(ctx)
	r.left(2)
	r.smtp.set(func() { clear(r.smtp.at) })
	r.later()
	r.send()
	r.left(3)
	if got := r.panel().Element(last); got["status"] != "sent" {
		t.Errorf("after the stop: %v, %v", got["status"], got["reason"])
	}
}

func TestFifteenHours_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.smtp.set(func() { r.smtp.say["greeting"] = "drop" })
	r.write(anaWrites, toSend())
	r.send()
	r.is("sending", "waiting")
	ago := func(d time.Duration) { r.sql(`UPDATE {prefix}_answers SET asked_at = $1`, time.Now().Add(-d)) }
	ago(giveUpAfter - time.Minute)
	r.later()
	r.send()
	r.is("sending", "waiting")
	ago(giveUpAfter + time.Minute)
	r.smtp.set(func() { clear(r.smtp.say) })
	r.later()
	r.send()
	if a := r.is("failed", "unreachable"); a.Text != ourText {
		t.Errorf("the text became %q", a.Text)
	}
	r.left(0)

	// Asked for long ago, and seen now only: the card was out of reach.
	r.panel().Write(anaWrites, officeext.Put(answerID, toSend(func(a map[string]any) {
		a["tries"], a["at"] = 1, time.Now().Add(-15*time.Hour).UTC().Format(time.RFC3339)
	})))
	r.sql(`UPDATE {prefix}_threads SET checked_at = now() - interval '2 hours'`)
	r.read()
	r.is("failed", "late")
	r.send()
	r.left(0)
}

func TestTheScheduleFindsAnAnswerWhoseEventNeverCame_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.panel().Write(anaWrites, officeext.Put(answerID, toSend()))
	r.read()
	r.is("to_send", "")
	r.sql(`UPDATE {prefix}_threads SET checked_at = now() - interval '61 minutes'`)
	r.read()
	r.send()
	r.is("sent", "")
	r.left(1)
}

func TestTheMostAnswers_Integration(t *testing.T) {
	r := newAnswerRig(t)
	fill := func(n int, ago string) {
		r.sql(`DELETE FROM {prefix}_sends`)
		r.sql(`INSERT INTO {prefix}_sends (installation_id, at) SELECT $1, now() - $2::interval FROM generate_series(1, $3)`, r.in.ID, ago, n)
	}
	tries, took := 0, 0
	for _, c := range []struct {
		n      int
		ago    string
		reason string
	}{
		{maxAnswersAnHour - 1, "1 minute", ""}, {maxAnswersAnHour, "1 minute", "hour"},
		{maxAnswersADay - 1, "2 hours", ""}, {maxAnswersADay, "2 hours", "day"},
	} {
		fill(c.n, c.ago)
		r.write(anaWrites, toSend(func(a map[string]any) { a["tries"] = tries }))
		r.send()
		if c.reason == "" {
			took++
			r.is("sent", "")
			r.sql(`DELETE FROM {prefix}_answers`)
			tries = 0
		} else if a := r.is("failed", c.reason); a.Text != ourText {
			t.Error("the text was lost")
		} else {
			tries = a.Tries
		}
		r.left(took)
	}
	r.sql(`DELETE FROM {prefix}_answers`)
	r.sql(`DELETE FROM {prefix}_sends`)
	for n, want := range map[int]string{maxAnswer: "", maxAnswer + 1: "too_long"} {
		r.write(anaWrites, toSend(func(a map[string]any) { a["text"] = strings.Repeat("é", n) }))
		if want != "" {
			if a := r.is("failed", want); len([]rune(a.Text)) != n {
				t.Error("the text was cut")
			}
		} else {
			r.is("sending", "")
			r.send()
		}
		r.sql(`DELETE FROM {prefix}_answers`)
	}
	r.write(anaWrites, toSend(func(a map[string]any) { a["text"] = " \n\t" }))
	r.is("failed", "empty")
	r.left(took + 1)
}

func TestAnInstallationOf100OnlyReadsUntilItsUpdate_Integration(t *testing.T) {
	r := &answerRig{rig: newRig(t)}
	sentFolder(t, r.mail.box)
	reads := func(s map[string]any) { delete(s, "smtpHost") }
	r.in = r.office.InstallVersion("1.0.0", answers(reads))
	r.read()
	r.receive(letter{ID: "msg-1", Subject: "My order", Text: "Where is my order?"})
	r.card = r.cards(1)[0]
	sendAgain := func(tries int) { r.write(anaWrites, toSend(func(a map[string]any) { a["tries"] = tries })) }
	sendAgain(0)
	tries := r.is("failed", "version").Tries
	raw, _ := json.Marshal(answers())
	if res, err := r.inbox.Check(t.Context(), r.installation(), raw); err != nil || res.Choices["smtpHost"] != nil {
		t.Errorf("a check of 1.0.0: %v, %v", res, err)
	}

	kept := func(s map[string]any) { s["password"] = officeexttest.Keep }
	refused := r.in.Update("1.1.0", answers(kept, func(s map[string]any) { s["smtpHost"] = strings.Repeat("x", 201) }))
	if refused.OK || refused.Problem.Field != "smtpHost" || r.installation().Version != "1.0.0" {
		t.Errorf("a server of 201 characters: %+v, on %s", refused, r.installation().Version)
	}
	sendAgain(tries)
	if tries = r.is("failed", "version").Tries; tries != 2 {
		t.Errorf("%d tries, want 2", tries)
	}
	r.send()
	r.left(0)

	// An email that arrives before the update is not skipped by it.
	r.mail.arrive(letter{ID: "msg-2", From: "bob@client.example", Subject: "Another", Text: "Hello"}.String())
	if a := r.in.Update("1.1.0", answers(kept)); !a.OK || r.installation().Version != "1.1.0" {
		t.Fatalf("the update: %+v, on %s", a.Problem, r.installation().Version)
	}
	r.read()
	r.cards(2)
	sendAgain(tries)
	r.send()
	r.is("sent", "")
	r.left(1)
}

func TestSettingsThatChangeStopWhatWaits_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.write(anaWrites, toSend())
	r.in.Configure(answers(func(s map[string]any) { s["folder"] = "Support" }))
	r.send()
	r.is("failed", "settings")
	r.left(0)
}

func TestACardThatIsGoneOrOutOfReach_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.write(anaWrites, toSend())
	r.in.Off()
	r.send()
	r.left(0)
	r.in.On()
	r.later()
	r.send()
	r.is("sent", "")

	id := "a-00000000000000000000000000000001"
	r.panel().Write(anaWrites, officeext.Put(id, toSend()))
	r.changed()
	r.remove(r.card)
	r.send()
	r.left(1)
	if n := r.number(`SELECT count(*)::int FROM {prefix}_answers WHERE state = 'queued'`); n != 1 {
		t.Errorf("%d wait: the card may come back", n)
	}
	r.sql(`UPDATE {prefix}_answers SET asked_at = now() - interval '15 hours'`)
	r.later()
	r.send()
	r.sql(`UPDATE {prefix}_threads SET checked_at = now() - interval '2 hours'`)
	r.read()
	if n := r.number(`SELECT count(*)::int FROM {prefix}_threads`); n != 0 {
		t.Error("the conversation of a deleted card is kept")
	}
}

func TestNoCopy_Integration(t *testing.T) {
	r := newAnswerRig(t)
	must(t, r.mail.box.Delete("Sent"))
	r.write(anaWrites, toSend())
	r.send()
	r.later()
	r.send()
	if a := r.is("sent", ""); !a.NoCopy {
		t.Error("nobody is told that there is no copy")
	}
	r.left(1)
}

func TestSTARTTLSIsRequired_Integration(t *testing.T) {
	r := newAnswerRig(t)
	closed := mustPort(t, freePort(t))
	r.inbox.smtpPorts = [2]int{closed, r.smtp.ports[1]}
	r.smtp.set(func() { r.smtp.auths = "LOGIN" })
	r.write(anaWrites, toSend())
	r.send()
	r.is("sent", "")
	r.left(1)

	r.smtp.set(func() { r.smtp.noTLS = true; r.smtp.logins = 0 })
	r.write(anaWrites, toSend(func(a map[string]any) { a["text"] = "x" }))
	r.is("sent", "changed")
	if got := check(r, nil); got != "smtpHost" {
		t.Errorf("a server without a protected connection: %q", got)
	}
	if r.smtp.logins != 0 {
		t.Error("the password was given in the clear")
	}
}

// check answers the setting a check complains of.
func check(r *answerRig, change func(map[string]any)) string {
	r.t.Helper()
	s := answers()
	if change != nil {
		change(s)
	}
	a := r.in.Check(s)
	if a.Problem == nil {
		return ""
	}
	return a.Problem.Field
}

func TestTheCheckSignsInAndSendsNothing_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.smtp.set(func() { r.smtp.logins = 0 })
	if got := check(r, nil); got != "" || r.smtp.logins != 1 {
		t.Errorf("a right server: %q, %d logins", got, r.smtp.logins)
	}
	if got := check(r, func(s map[string]any) { s["smtpHost"] = "" }); got != "smtpHost" {
		t.Errorf("a server that is not known: %q", got)
	}
	if got := check(r, func(s map[string]any) { s["smtpHost"] = "other.acme.test" }); got != "smtpHost" {
		t.Errorf("a server that is another: %q", got)
	}
	r.smtp.set(func() { r.smtp.say["login"] = "535 no" })
	if got := check(r, nil); got != "password" {
		t.Errorf("a refused password: %q", got)
	}
	r.smtp.set(func() { clear(r.smtp.say) })
	allowPrivate(false)
	defer allowPrivate(true)
	_, _, err := r.inbox.dialSMTP(t.Context(), smtpName)
	if err == nil {
		t.Fatal("a private address was reached")
	}
	if said := explainSending(sendingReason(err), smtpName, settings{}); said.Message["en"] != explainSending(reasonUnreachable, smtpName, settings{}).Message["en"] {
		t.Errorf("our own network reads %q", said.Message["en"])
	}
	r.left(0)
}

func TestTheCommonProviders(t *testing.T) {
	for imapHost, want := range map[string]string{
		"mail.infomaniak.com": "mail.infomaniak.com", "imap.gmail.com": "smtp.gmail.com", "IMAP.fastmail.com": "smtp.fastmail.com", "mail.elsewhere.example": "",
	} {
		got, err := smtpHost(settings{}, imapHost)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%s sends by %q, %v", imapHost, got, err)
		}
	}
	if got, _ := smtpHost(settings{SMTPHost: "typed.example"}, gmail); got != "typed.example" {
		t.Errorf("what was typed became %q", got)
	}
}

func TestNoHeaderIsAdded(t *testing.T) {
	l := letterOut{From: teamAddress, To: recipient(element{From: person{Name: "Lea\r\nBcc: bob@evil.example", Address: theirs}}, teamAddress), ID: "ours@acme.test", Text: ".\r\nQUIT\r\n\x00é"}
	l.Subject = "Hi\r\nBcc: bob@evil.example\r\n\r\nBody"
	l.InReplyTo = "a>\r\nBcc: bob@evil.example"
	l.References = []string{"ok@x", "a b", "a\r\nBcc: x@y", "é@x", "<a>", strings.Repeat("i", 501)}
	raw, err := l.write(time.Now())
	must(t, err)
	msg, _ := sentMail{Raw: string(raw)}.read(t)
	names := slices.Sorted(maps.Keys(msg.Header))
	want := []string{"Content-Transfer-Encoding", "Content-Type", "Date", "From", "Message-Id", "Mime-Version", "References", "Subject", "To"}
	if !slices.Equal(names, want) {
		t.Errorf("headers %q", names)
	}
	if got := msg.Header.Get("References"); got != "<ok@x>" {
		t.Errorf("references %q", got)
	}
	to, err := msg.Header.AddressList("To")
	if err != nil || len(to) != 1 || to[0].Address != theirs {
		t.Errorf("to %v, %v", to, err)
	}
	if strings.Contains(string(raw), "\x00") {
		t.Error("a control character left")
	}

	for _, bad := range []string{"", "no address", "bob@x.example, lea@x.example", "bob@x.example>\r\nRCPT TO:<c@d.example", "é@x.example", teamAddress, strings.ToUpper(teamAddress), "Bob <bob@x.example>"} {
		if got := recipient(element{From: person{Address: bad}}, teamAddress); got.Address != "" {
			t.Errorf("%q would be written to as %q", bad, got.Address)
		}
	}
}

func TestSubjectsAndReferences(t *testing.T) {
	for in, want := range map[string]string{"Order": "Re: Order", "RE: Order": "RE: Order", "Rép : Order": "Rép : Order", "": "Re: (no subject)", "Report": "Re: Report"} {
		if got := answerSubject(in); got != want {
			t.Errorf("%q became %q", in, got)
		}
	}
	var ids []string
	for i := range maxReferences + 5 {
		ids = append(ids, fmt.Sprint("m", i))
	}
	got := references(ids)
	if len(got) != maxReferences || got[0] != "m0" || got[1] != "m6" || got[maxReferences-1] != "m24" || len(references(ids[:maxReferences])) != maxReferences {
		t.Errorf("references %v", got)
	}
}

func mustPort(t *testing.T, s string) (n int) {
	t.Helper()
	_, err := fmt.Sscan(s, &n)
	must(t, err)
	return n
}

// Two instances read the same panel before either noted the answer.
func TestOneSendIsTakenOnce_Integration(t *testing.T) {
	r := newAnswerRig(t)
	r.write(anaWrites, toSend())
	th, _, err := r.inbox.db.threadOf(t.Context(), r.in.ID, r.card.ID)
	must(t, err)
	row := sending{Card: r.card.ID, Element: answerID, Thread: th.ID, Approved: "x", State: stateQueued, Asked: time.Now()}
	try := func(what string) {
		t.Helper()
		if ours, err := r.inbox.db.ask(t.Context(), r.in.ID, row, 0); err != nil || ours {
			t.Errorf("%s: taken again, %v", what, err)
		}
	}
	try("queued")
	r.send()
	try("sent")
	r.sql(`UPDATE {prefix}_answers SET state = 'failed', tries = 1`)
	try("failed, and the Send of before")
	r.sql(`UPDATE {prefix}_answers SET state = 'sent', tries = 0`)
}
