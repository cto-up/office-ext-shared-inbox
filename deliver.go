package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

const (
	// maxFiles is how many files of one email go on its card.
	maxFiles = 20
	// smallImage is the size under which an image shown in the text is taken
	// for the logo of a signature, which every answer repeats.
	smallImage = 10_000
	// maxAnHour is how many emails of one address are taken.
	maxAnHour = 30
	// maxCardsADay is how many cards one mailbox makes.
	maxCardsADay = 300
	// hopeless is how long one email that Office fails on may hold back those
	// after it.
	hopeless = 24 * time.Hour
)

// Why an email made no card. They are counted, by day.
const (
	countAutomatic = "automatic"
	countTooMany   = "too many from one address"
	countCards     = "too many cards in a day"
	countFailed    = "refused by Office"
)

// Why a file is not on the card, as the panel knows them.
const (
	leftTooMany    = "too_many"
	leftTooLarge   = "too_large"
	leftType       = "type"
	leftEmpty      = "empty"
	leftUnreadable = "unreadable"
	leftSmallImage = "small_image"
	leftStorage    = "storage"
	leftOff        = "files_off"
)

var fileRefusals = map[string]string{
	"too_large": leftTooLarge, "invalid_attachment": leftType, "attachments_off": leftOff, "plan_limit_reached": leftStorage,
}

var errNoBoard = errors.New("no board of a team is open to this extension")

func codeOf(err error) string {
	var refused *officeext.OfficeError
	if errors.As(err, &refused) {
		return refused.Code
	}
	return ""
}

func (r *reading) identity(m mailinbox.Mail) identity {
	id := identity{Sender: r.box.hash(strings.ToLower(m.From.Address)), ArrivedAt: arrival(m)}
	if m.MessageID != "" {
		id.MessageID = r.box.hash(m.MessageID)
		id.Key = r.box.hash(strings.Join([]string{m.MessageID, m.Date.UTC().String(), m.From.Address}, "\n"))
	} else {
		id.Key = r.box.hash(strings.Join([]string{m.From.Address, m.Date.UTC().String(), m.Subject, fmt.Sprint(m.Size), m.Text}, "\n"))
	}
	answers := slices.Concat(m.InReplyTo, lastOf(m.References, lookedAt))
	for _, a := range lastOf(answers, lookedAt) {
		id.Answers = append(id.Answers, r.box.hash(a))
	}
	return id
}

func lastOf(s []string, n int) []string { return s[max(0, len(s)-n):] }

// arrival decides how many emails one address sent in an hour, also after an
// outage.
func arrival(m mailinbox.Mail) time.Time {
	if m.Arrived.IsZero() {
		return time.Now()
	}
	return m.Arrived
}

// take makes of an email what there is to make: a card, more on a card, or one
// more in a count.
func (r *reading) take(ctx context.Context, m mailinbox.Mail) error {
	if m.Automatic {
		return r.count(ctx, countAutomatic)
	}
	id := r.identity(m)
	msg, t, known, err := r.db.message(ctx, r.box, id.Key)
	if err != nil || known && msg.Done {
		return err
	}
	if !known {
		reason, err := r.keep(ctx, id)
		if err != nil {
			return err
		}
		if reason != "" {
			return r.count(ctx, reason)
		}
		if msg, t, _, err = r.db.message(ctx, r.box, id.Key); err != nil {
			return err
		}
	}
	err = r.deliver(ctx, &msg, t, m)
	var refused *officeext.OfficeError
	if errors.As(err, &refused) && (contentRefused(refused.Code) || refused.Status == 0 && refused.Code == "" && time.Since(msg.Created) > hopeless) {
		r.log.Error("an email was given up", "installation", r.box.Installation, "tool", refused.Tool, "code", refused.Code)
		if err := r.count(ctx, countFailed); err != nil {
			return err
		}
		return r.db.giveUp(ctx, r.box, msg)
	}
	return err
}

// contentRefused is a refusal of what the email holds, which no wait mends.
func contentRefused(code string) bool {
	return slices.Contains([]string{"invalid_argument", "invalid_text", "invalid_title", "text_too_long"}, code)
}

// keep finds the email's conversation and notes both, unless a limit says no.
func (r *reading) keep(ctx context.Context, id identity) (reason string, err error) {
	n, err := r.db.arrivedWithinAnHour(ctx, r.box, id)
	if err != nil {
		return "", err
	}
	if n >= maxAnHour {
		return countTooMany, nil
	}
	threadID, known, err := r.db.find(ctx, r.box, id)
	if err != nil {
		return "", err
	}
	if threadID == "" {
		if n, err = r.db.cardsToday(ctx, r.box); err != nil {
			return "", err
		}
		if n >= maxCardsADay {
			return countCards, nil
		}
	}
	why := ""
	switch {
	case known:
		why = followsOther
	case len(id.Answers) > 0:
		why = followsEarlier
	}
	return "", r.db.add(ctx, r.box, id, threadID, why)
}

func (r *reading) deliver(ctx context.Context, msg *message, t thread, m mailinbox.Mail) error {
	if t.Card != "" {
		err := r.in.Office.Call(ctx, "office_get_item", map[string]string{"id": t.Card}, nil)
		if codeOf(err) == "not_found" {
			t, err = r.db.leaveCard(ctx, t, msg)
		}
		if err != nil {
			return err
		}
	}
	if t.Card == "" {
		card, err := r.card(ctx, t, m)
		if err != nil {
			return err
		}
		if err := r.db.setCard(ctx, t, card); err != nil {
			return err
		}
		t.Card = card
	}
	if err := r.attach(ctx, t.Card, msg, m.Attachments); err != nil {
		return err
	}
	err := r.show(ctx, t, *msg, m, panelRoom)
	if codeOf(err) == "invalid_argument" {
		// Somebody else wrote in the panel: it holds more than we counted.
		err = r.show(ctx, t, *msg, m, panelRoomTight)
	}
	return err
}

// card is the thread's: the one a lost answer hides, else a new one.
func (r *reading) card(ctx context.Context, t thread, m mailinbox.Mail) (string, error) {
	if t.Creating {
		var found struct{ Items []struct{ ID string } }
		if err := r.in.Office.Call(ctx, "office_list_items", map[string]string{"query": refLabel + t.Ref}, &found); err != nil {
			return "", err
		}
		if len(found.Items) > 0 {
			return found.Items[0].ID, nil
		}
	}
	if err := r.db.creating(ctx, t); err != nil {
		return "", err
	}
	return r.create(ctx, title(m), description(t, m))
}

// create makes a card on the team's board, which may be another one since.
func (r *reading) create(ctx context.Context, title, description string) (string, error) {
	if r.box.Board == "" {
		if err := r.findBoard(ctx); err != nil {
			return "", err
		}
	}
	id, err := newCard(ctx, r.in, r.box.Board, title, description)
	if code := codeOf(err); code == "not_found" || code == "not_team_member" {
		if err := r.findBoard(ctx); err != nil {
			return "", err
		}
		return newCard(ctx, r.in, r.box.Board, title, description)
	}
	return id, err
}

// newCard is for who the settings name, else for nobody.
func newCard(ctx context.Context, in officeext.Installation, board, title, description string) (string, error) {
	card := officeext.Card{Title: title, Description: description, Board: board, OwnerID: cmp.Or(in.Setting("ownerId"), officeext.Nobody)}
	id, err := in.Office.CreateCard(ctx, card)
	if codeOf(err) == "owner_not_in_team" {
		card.OwnerID = officeext.Nobody
		return in.Office.CreateCard(ctx, card)
	}
	return id, err
}

// findBoard keeps the board that is there already, else takes the first by
// name: the extension is made for one team.
func (r *reading) findBoard(ctx context.Context) error {
	board, err := teamBoard(ctx, r.in.Office, r.box.Board)
	if err != nil {
		return err
	}
	r.box.Board = board
	return r.db.setBoard(ctx, r.box, board)
}

func teamBoard(ctx context.Context, office *officeext.Office, now string) (string, error) {
	type board struct{ Kind, TeamID, Name string }
	var open struct{ Boards []board }
	if err := office.Call(ctx, "office_list_boards", nil, &open); err != nil {
		return "", err
	}
	teams := slices.DeleteFunc(open.Boards, func(b board) bool { return b.Kind != "TEAM" || b.TeamID == "" })
	if len(teams) == 0 {
		return "", errNoBoard
	}
	if slices.ContainsFunc(teams, func(b board) bool { return b.TeamID == now }) {
		return now, nil
	}
	first := slices.MinFunc(teams, func(a, b board) int { return strings.Compare(a.Name+a.TeamID, b.Name+b.TeamID) })
	return first.TeamID, nil
}

// attach puts the email's files on the card, one by one, each noted: a stop
// goes on from the next one. Each leaves the memory once it is there.
func (r *reading) attach(ctx context.Context, card string, msg *message, files []attachment) error {
	for i := len(msg.Files); i < min(len(files), maxFiles); i++ {
		f := &files[i]
		left := leftBefore(*f)
		if left == "" {
			err := r.in.Office.AttachFile(ctx, card, f.Name, f.Data)
			if left = fileRefusals[codeOf(err)]; err != nil && left == "" {
				return err
			}
		}
		f.Data = nil
		if err := r.db.addFile(ctx, r.box, msg, left); err != nil {
			return err
		}
	}
	return nil
}

func leftBefore(f attachment) string {
	switch {
	case f.Size > officeext.MaxFileBytes:
		return leftTooLarge
	case f.Size == 0:
		return leftEmpty
	case f.Data == nil:
		return leftUnreadable
	case f.Inline && f.Size < smallImage && strings.HasPrefix(f.ContentType, "image/"):
		return leftSmallImage
	}
	return ""
}

// show puts the email in the panel, and the oldest out of it when it is full.
func (r *reading) show(ctx context.Context, t thread, msg message, m mailinbox.Mail, room int) error {
	in, out, err := r.db.panel(ctx, t, msg.Key)
	if err != nil {
		return err
	}
	kind := typeMessage
	if len(in) == 0 {
		kind = typeFirst
	}
	id := elementID(msg.Key)
	e := elementOf(kind, msg.N, m, msg.Files)
	size := sizeOf(id, e)
	leave := makeRoom(in, size, room)
	for _, ops := range posts(id, e, leave, out+len(leave)) {
		if _, err := r.in.Office.Apply(ctx, t.Card, app, ops...); err != nil {
			return err
		}
	}
	gone := make([]string, len(leave))
	for i, l := range leave {
		gone[i] = l.Key
	}
	return r.db.finish(ctx, r.box, msg, size, gone)
}

// notices say that emails written by a person made no card, in one card a day
// for a mailbox. What a machine wrote is counted only.
var notices = map[string]string{
	countTooMany: fmt.Sprintf("One address sent more than %d emails in an hour: the next ones made no card.", maxAnHour),
	countCards:   fmt.Sprintf("This mailbox made %d cards in a day, the most it can: the next emails made none.", maxCardsADay),
	countFailed:  "Office refused what an email holds.",
}

func (r *reading) count(ctx context.Context, reason string) error {
	told := false
	if why := notices[reason]; why != "" {
		already, err := r.db.toldToday(ctx, r.box)
		if err != nil {
			return err
		}
		if !already {
			if _, err := r.create(ctx, "Some emails of today made no card", why+" Open the mailbox to read them."); err != nil {
				return err
			}
			told = true
		}
	}
	r.log.Info("an email made no card", "installation", r.box.Installation, "reason", reason)
	return r.db.count(ctx, r.box, reason, told)
}
