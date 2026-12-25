package main

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

// The states of a sending in the table. A stop in opening left nothing with the
// mail server; a stop in handing may have.
const (
	stateIdle    = "idle"
	stateQueued  = "queued"
	stateOpening = "opening"
	stateHanding = "handing"
	stateSent    = "sent"
	stateFailed  = "failed"
)

const (
	// maxSends is how many mailboxes send at once.
	maxSends = 4
	// openTime is for all that comes before the email is given, and sendLease
	// longer than that, or than what follows.
	openTime  = 2 * time.Minute
	sendLease = 5 * time.Minute
	copyTime  = 30 * time.Second
	// The waits between two tries of an answer that surely did not leave.
	firstRetry = time.Minute
	lastRetry  = time.Hour
	tellRetry  = 5 * time.Minute
)

// What became of the copy in the mailbox. "" is not known yet.
const (
	copyThere   = "there"
	copyMissing = "missing"
)

// sending is an answer a person asked to send.
type sending struct {
	Card, Element, Thread, Approved, State, Reason, Copy string
	Tries, Attempts, N                                   int
	Asked                                                time.Time
	Ended                                                *time.Time
	Lease                                                string
}

// shown is what to change in the panel for it to say what the row says; nil
// when it does. same is false when the text is no longer the one sent.
func (r sending) shown(a answer, same bool) map[string]any {
	want := answer{Status: r.State, Reason: r.Reason, At: r.Asked.UTC().Format(time.RFC3339), Tries: r.Tries, N: r.N, NoCopy: r.Copy == copyMissing}
	if r.Ended != nil {
		want.At = r.Ended.UTC().Format(time.RFC3339)
	}
	switch r.State {
	case stateQueued, stateOpening, stateHanding:
		want.Status = statusSending
	case stateSent:
		if !same {
			want.Reason = reasonChanged
		}
	}
	if a.Status == want.Status && a.Reason == want.Reason && a.Tries == want.Tries && a.N == want.N && a.NoCopy == want.NoCopy {
		return nil
	}
	fields := map[string]any{"status": want.Status, "reason": want.Reason, "at": want.At, "tries": want.Tries}
	if want.N > 0 {
		fields["n"] = want.N
	}
	if want.NoCopy || a.NoCopy {
		fields["noCopy"] = want.NoCopy
	}
	return fields
}

func (x *inbox) sendSoon() {
	select {
	case x.wakeSend <- struct{}{}:
	default:
	}
}

// answering sends what waits, one mailbox at a time in each of a few hands.
func (x *inbox) answering(ctx context.Context, all *officeext.Installations) {
	var wg sync.WaitGroup
	defer wg.Wait()
	tick := time.NewTicker(x.every)
	defer tick.Stop()
	for {
		if err := x.sendDue(ctx, all, &wg); err != nil && ctx.Err() == nil {
			x.log.Error("the answers were not looked at", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-x.wakeSend:
		}
	}
}

func (x *inbox) sendDue(ctx context.Context, all *officeext.Installations, wg *sync.WaitGroup) error {
	if err := x.db.sweep(ctx); err != nil {
		return err
	}
	due, err := x.db.due(ctx)
	if err != nil || len(due) == 0 {
		return err
	}
	list, err := all.List(ctx)
	if err != nil {
		return err
	}
	for _, in := range list {
		if due[in.ID] && x.beginSending(in.ID) {
			wg.Go(func() {
				defer x.endSending(in.ID)
				select {
				case x.sends <- struct{}{}:
					defer func() { <-x.sends }()
					x.sendAll(ctx, in)
				case <-ctx.Done():
				}
			})
		}
	}
	return nil
}

func (x *inbox) beginSending(id string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.sending[id] {
		return false
	}
	x.sending[id] = true
	return true
}

func (x *inbox) endSending(id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.sending, id)
}

// sendAll sends what is due of one mailbox, and says in the panels what became
// of it.
func (x *inbox) sendAll(ctx context.Context, in officeext.Installation) {
	s, err := readSettings(in.Settings)
	if err != nil {
		x.log.Error("the settings of an installation are not valid", "installation", in.ID)
		return
	}
	box, err := x.db.mailbox(ctx, in.ID)
	for err == nil && ctx.Err() == nil {
		var row sending
		var ok bool
		if row, ok, err = x.db.claim(ctx, in.ID); !ok {
			break
		}
		err = x.send(ctx, in, s, box, row)
	}
	if err == nil {
		err = x.tellAll(ctx, in, box)
	}
	if err != nil && ctx.Err() == nil {
		x.log.Error("an answer was not followed to its end", "installation", in.ID, "error", err)
	}
}

// outcome is what became of one try. raw is there when it was sent.
type outcome struct {
	state, reason string
	raw           []byte
	messageID     string
}

func failed(reason string) outcome { return outcome{state: stateFailed, reason: reason} }

// again is for what surely did not leave.
func again(reason string) outcome { return outcome{state: stateQueued, reason: reason} }

func (x *inbox) send(ctx context.Context, in officeext.Installation, s settings, box mailbox, row sending) error {
	open, cancel := context.WithTimeout(ctx, openTime)
	defer cancel()
	o, err := x.try(open, in, s, box, row)
	if err != nil {
		x.log.Warn("an answer was not sent yet", "installation", in.ID, "office", codeOf(err))
		o = again(row.Reason)
	}
	x.log.Info("an answer", "installation", in.ID, "state", o.state, "reason", o.reason, "attempt", row.Attempts)

	// What the mail server did is noted whatever stops the service.
	ctx, end := context.WithTimeout(context.WithoutCancel(ctx), sendLease)
	defer end()
	if ours, err := x.db.ended(ctx, in.ID, box, row, o); err != nil || !ours {
		return err
	}
	if err := x.tell(ctx, in, box, row); err != nil {
		x.log.Warn("a panel was not told of an answer", "installation", in.ID, "office", codeOf(err))
	}
	if o.state == stateSent {
		return x.leaveCopy(ctx, in, s, box, row, o)
	}
	return nil
}

// try goes as far as the mail server lets it. The answer is read again right
// before it is given: from then on nothing takes it back.
func (x *inbox) try(ctx context.Context, in officeext.Installation, s settings, box mailbox, row sending) (outcome, error) {
	c := &conversation{inbox: x, in: in, box: box, thread: thread{ID: row.Thread, Card: row.Card}}
	var err error
	if c.rows, err = x.db.answers(ctx, in.ID, row.Card); err != nil {
		return outcome{}, err
	}
	if c.state, err = in.Office.State(ctx, row.Card, app); err != nil {
		return outcome{}, err
	}
	a, ok := c.stands(row.Element, row)
	if !ok {
		return outcome{state: stateIdle}, nil
	}
	reason, err := c.refusal(ctx, a, row.Asked)
	if err != nil {
		return outcome{}, err
	}
	if reason != "" {
		return failed(reason), nil
	}
	l, err := c.letter(ctx)
	if err != nil {
		return outcome{}, err
	}
	l.Text, l.ID = a.Text, box.messageID(row.Card, row.Element, row.Approved, s.Address)
	raw, err := l.write(time.Now())
	if err != nil {
		return outcome{}, err
	}
	if err := x.db.keepAnswer(ctx, in.ID, box, row, l); err != nil {
		return outcome{}, err
	}

	out, err := x.openSMTP(ctx, in, box.SMTP, s)
	if err != nil {
		return refusedBy(err), nil
	}
	defer out.close()
	if err := out.address(l.From, l.To.Address); err != nil {
		return refusedBy(err), nil
	}
	if c.state, err = in.Office.State(ctx, row.Card, app); err != nil {
		return outcome{}, err
	}
	if _, ok := c.stands(row.Element, row); !ok {
		return outcome{state: stateIdle}, nil
	}
	if reason, err = x.db.handOver(ctx, in.ID, row); err != nil {
		return outcome{}, err
	}
	if reason != "" {
		return failed(reason), nil
	}
	out.keepOn()
	switch err := out.give(raw); {
	case errors.Is(err, errUnsure):
		return failed(reasonUnknown), nil
	case err != nil:
		return refusedBy(err), nil
	}
	return outcome{state: stateSent, raw: raw, messageID: l.ID}, nil
}

func refusedBy(err error) outcome {
	if reason := sendingReason(err); reason != reasonUnreachable {
		return failed(reason)
	}
	return again(reasonWaiting)
}

// sendingReason is reasonUnreachable for what may pass if it is tried later.
func sendingReason(err error) string {
	var cert *tls.CertificateVerificationError
	var no *refusal
	switch {
	case errors.Is(err, officeext.ErrSignInAgain):
		return reasonLogin
	case errors.As(err, &cert), errors.Is(err, errNoTLS):
		return reasonCertificate
	case !errors.As(err, &no) || no.code < 500:
		return reasonUnreachable
	case no.step == stepLogin:
		return reasonLogin
	case no.step == stepRecipient:
		return reasonRecipient
	}
	return reasonRefused
}

func (x *inbox) leaveCopy(ctx context.Context, in officeext.Installation, s settings, box mailbox, row sending, o outcome) error {
	if box.Host == gmail || box.Host == microsoft {
		return x.db.copied(ctx, in.ID, row, copyThere)
	}
	short, cancel := context.WithTimeout(ctx, copyTime)
	defer cancel()
	err := x.open(short, in, s, box.Host, func(m mailinbox.Mailbox) error { return mailinbox.SaveSent(short, m, o.messageID, o.raw) })
	if err == nil {
		return x.db.copied(ctx, in.ID, row, copyThere)
	}
	x.log.Warn("no copy of an answer was left in the mailbox", "installation", in.ID, "reason", reasonOf(err), "folder", !errors.Is(err, mailinbox.ErrNoSentFolder))
	return x.db.copied(ctx, in.ID, row, copyMissing)
}

// tell has the panel say what became of an answer. One that is not told now is
// told later.
func (x *inbox) tell(ctx context.Context, in officeext.Installation, box mailbox, row sending) error {
	err := x.settleCard(ctx, in, box, thread{ID: row.Thread, Card: row.Card}, nil)
	return errors.Join(err, x.db.told(ctx, in.ID, row, err == nil))
}

func (x *inbox) tellAll(ctx context.Context, in officeext.Installation, box mailbox) error {
	rows, err := x.db.untold(ctx, in.ID)
	for _, row := range rows {
		if err := x.tell(ctx, in, box, row); err != nil {
			x.log.Warn("a panel was not told of an answer", "installation", in.ID, "office", codeOf(err))
		}
	}
	return err
}
