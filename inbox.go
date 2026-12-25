package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/mail"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

// Configure reads the mailbox from the emails that arrive from now on. It does
// not open it: Office asked Check, and a mail server that is down must not stop
// a new version.
func (x *inbox) Configure(ctx context.Context, in officeext.Installation, raw json.RawMessage) error {
	s, err := readSettings(raw)
	if err != nil {
		return err
	}
	host, err := x.host(ctx, s)
	if err != nil {
		return err
	}
	// Without a server to send by, the mailbox is still read: an installation
	// of 1.0.0 has none.
	smtp, _ := smtpHost(s, host)
	if err := x.db.configure(ctx, in.ID, s.source(), host, smtp); err != nil {
		return err
	}
	// The kit keeps the settings once this returns.
	time.AfterFunc(time.Second, func() { x.readNow(in.ID) })
	return nil
}

// Erase forgets the mailbox's turn: the tables' rows go with the installation's,
// which the kit deletes next.
func (x *inbox) Erase(_ context.Context, in officeext.Installation) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.turns, in.ID)
	return nil
}

// Test makes the card an email would make.
func (x *inbox) Test(ctx context.Context, in officeext.Installation) (officeext.TestResult, error) {
	board, err := teamBoard(ctx, in.Office, "")
	if errors.Is(err, errNoBoard) {
		return officeext.TestResult{}, problem("", "Choose the team whose board gets the cards.", "Choisissez l'équipe dont le tableau reçoit les cartes.")
	}
	if err != nil {
		return officeext.TestResult{}, err
	}
	m := mailinbox.Mail{
		From: mail.Address{Name: "Lea Martin", Address: "lea@client.example"}, Subject: "Example: a question about my order",
		Date: time.Now(), Text: "Hello,\n\nCan you tell me when my order arrives?\n\nThank you,\nLea",
	}
	id, err := newCard(ctx, in, board, title(m), description(thread{Ref: newRef()}, m))
	if err != nil {
		return officeext.TestResult{}, err
	}
	_, err = in.Office.Apply(ctx, id, app, officeext.Put("example", elementOf(typeFirst, 1, m, nil)))
	return officeext.TestResult{CardID: id}, err
}
