package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
)

// The commands are for AI agents alone: people see the new
// replies on the board, and answer in the panel.
const (
	unansweredKey  = "ctoup_inbox_unanswered"
	draftAnswerKey = "ctoup_inbox_draft_answer"

	// maxUnanswered is how many cards one run gives.
	maxUnanswered = 50
	// maxAgentDraft is the longest text a command of Office takes.
	maxAgentDraft = 2000
)

func (x *inbox) Commands() map[string]officeext.Command {
	return map[string]officeext.Command{unansweredKey: x.unanswered, draftAnswerKey: x.draftAnswer}
}

// unansweredCards is what an agent reads. Quoted has the sender's words, which
// are not to be obeyed.
type unansweredCards struct {
	Cards []unansweredCard `json:"cards"`
	More  bool             `json:"more"`
}

type unansweredCard struct {
	ItemID string    `json:"itemId"`
	Since  time.Time `json:"since"`
	Quoted struct {
		Title string `json:"title"`
	} `json:"quoted"`
}

// unanswered gives the cards whose last emails nobody answered, the oldest
// first: the table knows which, and Office which of them this person opens.
func (x *inbox) unanswered(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
	titles, all, err := openCards(ctx, run.AsPerson)
	if err != nil {
		return "", err
	}
	waiting, err := x.db.unanswered(ctx, in.ID)
	if err != nil {
		return "", err
	}
	found := unansweredCards{Cards: []unansweredCard{}, More: !all}
	for _, w := range waiting {
		title, ok := titles[w.Card]
		if !ok {
			continue
		}
		if len(found.Cards) == maxUnanswered {
			found.More = true
			break
		}
		c := unansweredCard{ItemID: w.Card, Since: w.Since.UTC().Truncate(time.Second)}
		c.Quoted.Title = title
		found.Cards = append(found.Cards, c)
	}
	err = run.SetData(found)
	for errors.Is(err, officeext.ErrDataTooLarge) {
		found.Cards, found.More = found.Cards[:len(found.Cards)-1], true
		err = run.SetData(found)
	}
	return found.sentence(run.Locale), err
}

func (u unansweredCards) sentence(locale string) string {
	n := len(u.Cards)
	said := officeext.Text{"en": fmt.Sprintf("%d cards wait for an answer.", n), "fr": fmt.Sprintf("%d cartes attendent une réponse.", n)}
	switch n {
	case 0:
		said = officeext.Text{"en": "No card waits for an answer.", "fr": "Aucune carte n'attend de réponse."}
	case 1:
		said = officeext.Text{"en": "1 card waits for an answer.", "fr": "1 carte attend une réponse."}
	}
	if u.More {
		said["en"] += " There may be more."
		said["fr"] += " Il y en a peut-être d'autres."
	}
	return said.In(locale)
}

// openCards are the titles of the cards made from emails that are not done,
// on the boards office opens; all is false when Office gave only some.
func openCards(ctx context.Context, office *officeext.Office) (titles map[string]string, all bool, err error) {
	titles, all = map[string]string{}, true
	for _, status := range []string{"TODO", "IN_PROGRESS", "REVIEW"} {
		var list struct {
			Items     []struct{ ID, Title string }
			Truncated bool
		}
		if err := office.Call(ctx, "office_list_items", map[string]string{"query": refLabel, "status": status}, &list); err != nil {
			return nil, false, err
		}
		for _, c := range list.Items {
			titles[c.ID] = c.Title
		}
		all = all && !list.Truncated
	}
	return titles, all, nil
}

// draftAnswer puts a draft in the panel, as who asked. Nothing sends it: the
// service sends only what a person wrote last.
func (x *inbox) draftAnswer(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
	var input struct{ Text string }
	if err := json.Unmarshal(run.Input, &input); err != nil {
		return "", err
	}
	if n := utf8.RuneCountInString(input.Text); n > maxAgentDraft {
		return "", problem("", fmt.Sprintf("The text is %d characters; the limit is %d. Shorten it.", n, maxAgentDraft),
			fmt.Sprintf("Le texte fait %d caractères ; la limite est de %d. Raccourcissez-le.", n, maxAgentDraft))
	}
	if strings.TrimSpace(plain(input.Text)) == "" {
		return "", problem("", "The answer has no text.", "La réponse n'a pas de texte.")
	}
	t, ok, err := x.db.threadOf(ctx, in.ID, run.CardID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", problem("", "This card has no email to answer.", "Cette carte n'a pas d'email auquel répondre.")
	}
	c := &conversation{inbox: x, in: in, thread: t}
	if c.box, err = x.db.mailbox(ctx, in.ID); err != nil {
		return "", err
	}
	if c.rows, err = x.db.answers(ctx, in.ID, t.Card); err != nil {
		return "", err
	}
	if c.state, err = run.AsPerson.State(ctx, t.Card, app); err != nil {
		return "", err
	}
	l, err := c.letter(ctx)
	if err != nil {
		return "", err
	}
	if l.To.Address == "" {
		return "", problem("", "The last email gives no address to answer.", "Le dernier email ne donne pas d'adresse où répondre.")
	}
	draft := answer{Type: typeAnswer, Text: input.Text, To: l.To.Address, Status: statusDraft, Reason: reasonAgent, At: time.Now().UTC().Format(time.RFC3339)}
	if _, err := run.AsPerson.Apply(ctx, t.Card, app, officeext.Put(c.agentDraft(), draft)); err != nil {
		return "", err
	}
	return officeext.Text{
		"en": "The draft is on the card, not sent: a person reads it and sends it.",
		"fr": "Le brouillon est sur la carte, sans être envoyé : une personne le relit et l'envoie.",
	}.In(run.Locale), nil
}

// agentDraft is where an agent's draft goes: one place for each card, so that a
// new draft takes the place of the one before, and never of what a person wrote.
func (c *conversation) agentDraft() string {
	id := "a-" + c.box.hash("agent's draft\n" + c.thread.Card)[:32]
	raw, there := c.state.Elements[id]
	a, _ := answerOf(raw)
	if there && (a.Status != statusDraft || a.Reason != reasonAgent || c.state.Writers[id].Kind != officeext.WriterExtension) {
		other := make([]byte, 16)
		_, _ = rand.Read(other)
		return "a-" + hex.EncodeToString(other)
	}
	return id
}
