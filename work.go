package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	"github.com/cto-up/core-lib/pkg/shared/mailer/mailread"
	officeext "github.com/cto-up/office-ext-go"
)

type attachment = mailread.Part

const (
	pollEvery = 20 * time.Second
	// maxReads is how many mailboxes are read at once, and maxInHand how many
	// of them hold the content of an email: about 75 MB for one of 25 MB.
	maxReads  = 8
	maxInHand = 2
	// maxHold is the time one email may take, from the mail server to its card:
	// a slow server holds back everybody's.
	maxHold = 3 * time.Minute
	// The longest wait after failures: a server that refuses a password locks
	// the mailbox when it is asked too often.
	maxWait        = 5 * time.Minute
	maxWaitRefused = time.Hour
	// tellAfter is how long a mailbox may stay unread before a card says so, and
	// tellRefusedAfter when it refuses its password.
	tellAfter        = time.Hour
	tellRefusedAfter = 10 * time.Minute
	// checkAtOnce is how many conversations' cards are looked for after a
	// reading: under 9,000 calls a day, of the 20,000 Office answers.
	checkAtOnce = 2
	cleanup     = 10 * time.Second
)

var errTooSlow = errors.New("the email took too long")

// inbox is the extension.
type inbox struct {
	db       *store
	log      *slog.Logger
	lookupMX mxLookup
	every    time.Duration
	// port is 0 for that of IMAP over TLS.
	port      int
	smtpPorts [2]int
	inHand    chan struct{}
	reads     chan struct{}
	wake      chan struct{}
	sends     chan struct{}
	wakeSend  chan struct{}

	mu      sync.Mutex
	turns   map[string]*turn
	sending map[string]bool
	// cards has one change of a panel at a time, by a hash of the card.
	cards [64]sync.Mutex
}

// turn is when an installation's mailbox is read next.
type turn struct {
	running  bool
	failures int
	next     time.Time
}

func newInbox(db *store, log *slog.Logger) *inbox {
	return &inbox{
		db: db, log: log, lookupMX: net.DefaultResolver.LookupMX, every: pollEvery,
		inHand: make(chan struct{}, maxInHand), reads: make(chan struct{}, maxReads), wake: make(chan struct{}, 1),
		smtpPorts: submission, sends: make(chan struct{}, maxSends), wakeSend: make(chan struct{}, 1),
		turns: map[string]*turn{}, sending: map[string]bool{},
	}
}

// Work reads every mailbox, again and again, and sends the answers that wait.
func (x *inbox) Work(ctx context.Context, all *officeext.Installations) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { x.answering(ctx, all) })
	tick := time.NewTicker(x.every)
	defer tick.Stop()
	for {
		list, err := all.List(ctx)
		if err != nil && ctx.Err() == nil {
			x.log.Error("the installations were not read", "error", err)
		}
		for _, in := range list {
			if x.begin(in.ID) {
				wg.Go(func() { x.turn(ctx, in) })
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-x.wake:
		}
	}
}

func (x *inbox) begin(id string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	t := x.turns[id]
	if t == nil {
		t = &turn{}
		x.turns[id] = t
	}
	if t.running || time.Now().Before(t.next) {
		return false
	}
	t.running = true
	return true
}

func (x *inbox) turn(ctx context.Context, in officeext.Installation) {
	reason, moved := "", false
	select {
	case x.reads <- struct{}{}:
		reason, moved = x.read(ctx, in)
		<-x.reads
	case <-ctx.Done():
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	t := x.turns[in.ID]
	if t == nil {
		return
	}
	t.running = false
	if reason == "" || moved || reason == leaseLost {
		t.failures = 0
		return
	}
	t.failures++
	t.next = time.Now().Add(wait(x.every, t.failures, reason))
}

func wait(every time.Duration, failures int, reason string) time.Duration {
	longest := maxWait
	if refusedUs(reason) {
		longest = maxWaitRefused
	}
	return min(every<<min(failures-1, 20), longest)
}

// refusedUs says whether somebody has to act before the mailbox opens again.
func refusedUs(reason string) bool { return reason == loginRefused || reason == signInAgain }

// readNow has a mailbox read without waiting for its turn.
func (x *inbox) readNow(id string) {
	x.mu.Lock()
	if t := x.turns[id]; t != nil {
		t.next, t.failures = time.Time{}, 0
	}
	x.mu.Unlock()
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

// reading is one reading of one mailbox: the Store and the Handler of the mail
// library.
type reading struct {
	*inbox
	in   officeext.Installation
	box  mailbox
	stop context.CancelCauseFunc

	holds   bool
	overdue *time.Timer
	taken   int
}

// read answers why the mailbox was not read, and whether an email was taken.
func (x *inbox) read(ctx context.Context, in officeext.Installation) (reason string, moved bool) {
	s, err := readSettings(in.Settings)
	if err != nil {
		x.log.Error("the settings of an installation are not valid", "installation", in.ID)
		return officeFails, false
	}
	box, ours, err := x.db.lease(ctx, in.ID, s.source())
	if err != nil {
		x.log.Error("a mailbox was not taken", "installation", in.ID, "error", err)
		return officeFails, false
	}
	if !ours {
		return leaseLost, false
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	r := &reading{inbox: x, in: in, box: box, stop: stop}
	defer r.letGo()
	go r.keepLease(ctx)

	err = x.open(ctx, in, s, box.Host, func(m mailinbox.Mailbox) error { return mailinbox.Read(ctx, m, r, r) })
	r.free()
	if err == nil {
		r.worked(ctx)
		return "", r.taken > 0
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if errors.Is(err, context.Canceled) {
		return leaseLost, false
	}
	reason = reasonOf(err)
	x.log.Warn("a mailbox was not read to its end", "installation", in.ID, "reason", reason, "office", codeOf(err), "taken", r.taken)
	r.failed(ctx, reason, s)
	return reason, r.taken > 0
}

func (r *reading) keepLease(ctx context.Context) {
	tick := time.NewTicker(leaseTime / 3)
	defer tick.Stop()
	for lastly := time.Now(); ; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := r.db.renew(ctx, r.box)
		if err == nil {
			lastly = time.Now()
		} else if errors.Is(err, errLeaseLost) || time.Since(lastly) > leaseTime/2 {
			r.stop(errLeaseLost)
			return
		}
	}
}

func (r *reading) letGo() {
	ctx, cancel := context.WithTimeout(context.Background(), cleanup)
	defer cancel()
	if err := r.db.release(ctx, r.box); err != nil && !errors.Is(err, errLeaseLost) {
		r.log.Warn("a mailbox was not given back", "installation", r.box.Installation, "error", err)
	}
}

func (r *reading) worked(ctx context.Context) {
	err := errors.Join(r.db.works(ctx, r.box), r.db.forgetOld(ctx, r.box), r.forgetGone(ctx))
	if err != nil && ctx.Err() == nil {
		r.log.Warn("the conversations were not tidied", "installation", r.box.Installation, "error", err)
	}
}

// forgetGone forgets the conversations whose card was deleted, and settles the
// answers of the others: an event may never have come.
func (r *reading) forgetGone(ctx context.Context) error {
	threads, err := r.db.unchecked(ctx, r.box, checkAtOnce)
	if err != nil {
		return err
	}
	for _, t := range threads {
		err := r.settleCard(ctx, r.in, r.box, t, nil)
		gone := codeOf(err) == "not_found"
		if err != nil && !gone {
			return err
		}
		if err := r.db.checked(ctx, t, !gone); err != nil {
			return err
		}
	}
	return nil
}

// failed has a card say that the mailbox is not read, once.
func (r *reading) failed(ctx context.Context, reason string, s settings) {
	if reason == officeFails || reason == leaseLost {
		return
	}
	since, told, err := r.db.failing(ctx, r.box)
	if err != nil || told || since < tellAfter && !(refusedUs(reason) && since >= tellRefusedAfter) {
		return
	}
	text := "The team's mailbox is not read since " + time.Now().Add(-since).UTC().Format("2 January 2006, 15:04 UTC") + ". " +
		explain(reason, r.box.Host, s).Message["en"] +
		"\n\nAn administrator changes the settings under Organization › Extensions. No email is lost: those that arrived since become cards then."
	if _, err = r.create(ctx, "The shared inbox is not read", text); err == nil {
		err = r.db.toldOfFailure(ctx, r.box)
	}
	if err != nil {
		r.log.Warn("nobody was told that a mailbox is not read", "installation", r.box.Installation, "office", codeOf(err))
	}
}

func (r *reading) Position(context.Context) (uidValidity, lastUID uint32, err error) {
	return r.box.Validity, r.box.LastUID, nil
}

func (r *reading) Save(ctx context.Context, uidValidity, lastUID uint32) error {
	r.free()
	return r.db.save(ctx, r.box, uidValidity, lastUID)
}

// Seen is asked right before the content of an email is fetched: an email that
// is new waits here for its share of the memory.
func (r *reading) Seen(ctx context.Context, hash string) (bool, error) {
	seen, err := r.db.seen(ctx, r.box, hash)
	if err != nil || seen {
		return seen, err
	}
	select {
	case r.inHand <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	r.holds = true
	r.overdue = time.AfterFunc(maxHold, func() { r.stop(errTooSlow) })
	return false, nil
}

func (r *reading) MarkSeen(ctx context.Context, hash string) error {
	r.free()
	return r.db.markSeen(ctx, r.box, hash)
}

func (r *reading) free() {
	if r.holds {
		r.holds = false
		r.overdue.Stop()
		<-r.inHand
	}
}

func (r *reading) Name() string { return "shared inbox" }

// Automatic emails are asked for, to count them.
func (r *reading) Automatic() bool { return true }

func (r *reading) Claim(ctx context.Context, m mailinbox.Mail) (bool, error) {
	if err := r.take(ctx, m); err != nil {
		return false, fmt.Errorf("%w: %w", mailinbox.ErrLater, err)
	}
	r.taken++
	return true, nil
}
