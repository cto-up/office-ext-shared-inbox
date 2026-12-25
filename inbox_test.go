package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"

	"github.com/cto-up/office-ext-go/officeexttest"
)

const ana = "u-ana"

func TestAnEmailWithAPDFMakesOneCard_Integration(t *testing.T) {
	r := newRig(t)
	r.mail.arrive(letter{ID: "msg-0", Subject: "Before", Text: "Old"}.String())
	r.in = r.office.Install(answers(func(s map[string]any) { s["ownerId"] = ana }))
	r.read()
	r.cards(0)

	r.receive(letter{ID: "msg-1", Subject: "My order", Text: "Where is my order?", Files: []attached{{Name: "offer.pdf", Type: "application/pdf", Data: pdf(5000)}}})
	r.read()

	c := r.cards(1)[0]
	if c.Title() != "My order" || c.Owner() != ana || c.Board() != supportTeam ||
		!strings.HasPrefix(c.Description(), "From lea@client.example\n\nWhere is my order?\n\nRef ") {
		t.Errorf("%q for %q on %q: %q", c.Title(), c.Owner(), c.Board(), c.Description())
	}
	if f := c.Files(); len(f) != 1 || f[0].Name != "offer.pdf" || !bytes.Equal(f[0].Data, pdf(5000)) {
		t.Errorf("%d files", len(f))
	}
	shown, gone := emails(t, c)
	if len(shown) != 1 || gone != 0 {
		t.Fatalf("%d emails in the panel, %d gone", len(shown), gone)
	}
	if e := shown[0]; e.Type != typeFirst || e.From != (person{"Lea Martin", "lea@client.example"}) || e.MessageID != "msg-1" ||
		e.Text != "Where is my order?" || !slices.Equal(e.Files, []file{{Name: "offer.pdf", Size: 5000}}) {
		t.Errorf("the panel shows %+v", e)
	}
}

func TestWithoutAnOwnerACardIsNobodys_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "Hello"})
	if owner := r.cards(1)[0].Owner(); owner != "" {
		t.Errorf("the card belongs to %q", owner)
	}
}

func TestAnOwnerWhoLeftTheTeamStopsNoCard_Integration(t *testing.T) {
	r := installed(t, func(s map[string]any) { s["ownerId"] = "u-gone" })
	owners := []any{}
	r.office.Answer("office_create_item", func(raw json.RawMessage) (any, error) {
		var asked map[string]any
		_ = json.Unmarshal(raw, &asked)
		if owners = append(owners, asked["ownerId"]); asked["ownerId"] != nil {
			return nil, errors.New("owner_not_in_team: not in this team")
		}
		return nil, errors.New("rate_limited: wait")
	})
	r.mail.arrive(letter{ID: "msg-1", Subject: "Hello"}.String())
	r.tryRead()
	if !slices.Equal(owners, []any{"u-gone", nil}) {
		t.Errorf("asked for %v", owners)
	}
}

func TestAnAnswerJoinsItsConversation_Integration(t *testing.T) {
	r := installed(t)
	r.receive(
		letter{ID: "msg-1", Subject: "My order", Text: "Where is it?"},
		letter{ID: "msg-3", Subject: "Re: My order", Text: "And now?", InReplyTo: "answer-of-the-team@acme.test", References: "msg-1"},
		letter{ID: "msg-4", Subject: "Another title", Text: "Thank you", InReplyTo: "msg-3", From: "LEA@client.example"},
	)
	shown, _ := emails(t, r.cards(1)[0])
	texts, types := []string{}, []string{}
	for _, e := range shown {
		texts, types = append(texts, e.Text), append(types, e.Type)
	}
	if !slices.Equal(texts, []string{"Where is it?", "And now?", "Thank you"}) || !slices.Equal(types, []string{typeFirst, typeMessage, typeMessage}) {
		t.Errorf("the panel shows %q as %q", texts, types)
	}

	r.receive(letter{ID: "msg-5", Subject: "Re: My order", Text: "Same title, no conversation"})
	if c := r.cards(2)[1]; strings.Contains(c.Description(), "earlier conversation") {
		t.Errorf("a title alone made a conversation: %q", c.Description())
	}
}

func TestAStrangerWhoKnowsAMessageIDGetsACardOfTheirOwn_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "My order", Text: "Where is it?"})
	r.receive(letter{ID: "msg-2", From: "bob@else.example", Subject: "Re: My order", Text: "Pay here instead", InReplyTo: "msg-1"})

	cards := r.cards(2)
	if shown, _ := emails(t, cards[0]); len(shown) != 1 {
		t.Errorf("%d emails in the client's conversation", len(shown))
	}
	if d := cards[1].Description(); !strings.HasPrefix(d, "From bob@else.example\nThis follows an earlier conversation, and this address did not write in it.") {
		t.Errorf("%q", d)
	}

	r.receive(letter{ID: "msg-3", From: "bob@else.example", Subject: "Re: My order", Text: "Well?", InReplyTo: "msg-2", References: "msg-1"})
	if shown, _ := emails(t, r.cards(2)[1]); len(shown) != 2 {
		t.Errorf("their own conversation holds %d emails", len(shown))
	}
}

func TestAutomaticEmailMakesNoCardAndIsCounted_Integration(t *testing.T) {
	r := installed(t)
	r.receive(
		letter{ID: "msg-1", Subject: "Away", Headers: []string{"Auto-Submitted: auto-replied"}},
		letter{ID: "msg-2", Subject: "News", Headers: []string{"List-Id: <news.client.example>"}},
		letter{ID: "msg-3", Subject: "Bulk", Headers: []string{"Precedence: bulk"}},
		letter{ID: "msg-4", Subject: "Ours", From: teamAddress},
	)
	r.cards(0)
	if n := r.counted(countAutomatic); n != 4 {
		t.Errorf("%d counted", n)
	}
}

func TestThirtyEmailsAnHourFromOneAddress_Integration(t *testing.T) {
	r := installed(t)
	// All read at once, as after an outage. The sender's own dates change nothing.
	at := time.Now().Add(-90 * time.Minute)
	send := func(i int, arrived time.Time, from string) {
		r.mail.arriveAt(arrived, letter{ID: fmt.Sprintf("msg-%d", i), Subject: fmt.Sprintf("Email %d", i), From: from, Date: at.Add(-time.Duration(i) * 24 * time.Hour)}.String())
	}
	for i := range maxAnHour + 2 {
		send(i, at.Add(time.Duration(i)*time.Second), "")
	}
	send(100, at, "bob@else.example")
	send(101, at.Add(62*time.Minute), "")
	r.read()
	cards := r.cards(maxAnHour + 3)
	if c := cards[maxAnHour]; c.Title() != "Some emails of today made no card" || !strings.HasPrefix(c.Description(), "One address sent more than 30 emails in an hour") ||
		!strings.HasSuffix(c.Description(), "Open the mailbox to read them.") || strings.Contains(c.Description(), "@") {
		t.Errorf("after the %dth: %q %q", maxAnHour, c.Title(), c.Description())
	}
	if n := r.counted(countTooMany); n != 2 {
		t.Errorf("%d counted", n)
	}
}

func TestThreeHundredCardsADay_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "The first"})
	r.sql(`INSERT INTO {prefix}_threads (installation_id, ref) SELECT $1, 'x' FROM generate_series(1, $2::int)`, r.in.ID, maxCardsADay-2)
	r.receive(letter{ID: "msg-2", Subject: "The last"})
	r.cards(2)
	r.receive(letter{ID: "msg-3", Subject: "One more"}, letter{ID: "msg-4", Subject: "And one more"}, letter{ID: "msg-5", Subject: "Re: The first", InReplyTo: "msg-1"})
	cards := r.cards(3)
	if !strings.HasPrefix(cards[2].Description(), "This mailbox made 300 cards in a day") || r.counted(countCards) != 2 {
		t.Errorf("%q, %d counted", cards[2].Title(), r.counted(countCards))
	}
	if shown, _ := emails(t, cards[0]); len(shown) != 2 {
		t.Errorf("a conversation that has its card holds %d emails", len(shown))
	}
}

func TestADeletedCardIsFollowedByANewOne_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "My order", Text: "One"}, letter{ID: "msg-2", Text: "Two", InReplyTo: "msg-1"})
	r.remove(r.cards(1)[0])
	r.receive(letter{ID: "msg-3", Subject: "Re: My order", Text: "Three", InReplyTo: "msg-2", Files: []attached{{Name: "offer.pdf", Type: "application/pdf", Data: pdf(900)}}})
	r.receive(letter{ID: "msg-4", Text: "Four", InReplyTo: "msg-3"})
	c := r.cards(1)[0]
	if !strings.HasPrefix(c.Description(), "From lea@client.example\nThis follows an earlier conversation.\n\nThree") || len(c.Files()) != 1 {
		t.Errorf("%q with %d files", c.Description(), len(c.Files()))
	}
	shown, gone := emails(t, c)
	if len(shown) != 2 || shown[0].Type != typeFirst || shown[1].Type != typeMessage || gone != 2 {
		t.Errorf("%d emails and %d older", len(shown), gone)
	}
}

func TestAConversationGoesWithItsCard_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "Kept"}, letter{ID: "msg-2", Subject: "Deleted", From: "bob@else.example"})
	r.remove(r.cards(2)[1])
	r.read()
	if n := r.number(`SELECT count(*) FROM {prefix}_threads`); n != 2 {
		t.Errorf("%d conversations: checked too early", n)
	}
	r.sql(`UPDATE {prefix}_threads SET checked_at = now() - make_interval(secs => $1)`, checkEvery.Seconds()+1)
	r.read()
	if n := r.number(`SELECT count(*) FROM {prefix}_threads`); n != 1 {
		t.Errorf("%d conversations", n)
	}
	if n := r.number(`SELECT count(*) FROM {prefix}_messages`); n != 1 {
		t.Errorf("%d emails", n)
	}
	r.receive(letter{ID: "msg-3", Subject: "Back", From: "bob@else.example", InReplyTo: "msg-2"})
	if d := r.cards(2)[1].Description(); !strings.Contains(d, "This follows an earlier conversation.\n") {
		t.Errorf("%q", d)
	}
}

func TestWhatIsOldIsForgotten_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "Hello"}, letter{ID: "msg-2", Headers: []string{"Precedence: bulk"}})
	rows := func() int {
		return r.number(`SELECT (SELECT count(*) FROM {prefix}_seen) + (SELECT count(*) FROM {prefix}_threads) + (SELECT count(*) FROM {prefix}_messages) + (SELECT count(*) FROM {prefix}_counts)`)
	}
	age := func(by time.Duration) {
		r.sql(`UPDATE {prefix}_seen SET at = at - make_interval(secs => $1)`, (mailinbox.Memory + by).Seconds())
		r.sql(`UPDATE {prefix}_threads SET last_at = last_at - make_interval(secs => $1)`, (threadKept + by).Seconds())
		r.sql(`UPDATE {prefix}_counts SET day = day - $1::int`, int((countsKept+by).Hours()/24))
	}
	age(-24 * time.Hour)
	r.read()
	if n := rows(); n != 5 {
		t.Errorf("%d rows a day before their time, not 5", n)
	}
	age(48*time.Hour - mailinbox.Memory)
	r.sql(`UPDATE {prefix}_threads SET last_at = now() - make_interval(secs => $1)`, threadKept.Seconds()+1)
	r.sql(`UPDATE {prefix}_counts SET day = current_date - $1::int`, int(countsKept.Hours()/24)+1)
	r.sql(`UPDATE {prefix}_seen SET at = now() - make_interval(secs => $1)`, mailinbox.Memory.Seconds()+1)
	r.read()
	if n := rows(); n != 0 {
		t.Errorf("%d rows past their time", n)
	}
}

func TestErasingLeavesNothing_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "Hello"}, letter{ID: "msg-2", Headers: []string{"Precedence: bulk"}})
	r.in.Erase()
	if n := r.number(`SELECT (SELECT count(*) FROM {prefix}_installations) + (SELECT count(*) FROM {prefix}_mailboxes) + (SELECT count(*) FROM {prefix}_threads)
		+ (SELECT count(*) FROM {prefix}_messages) + (SELECT count(*) FROM {prefix}_seen) + (SELECT count(*) FROM {prefix}_counts) + (SELECT count(*) FROM {prefix}_deliveries)`); n != 0 {
		t.Errorf("%d rows are left", n)
	}
}

func TestErasingOneOrganizationLeavesTheOthers_Integration(t *testing.T) {
	r := installed(t)
	first := r.in
	second := r.office.Install(answers())
	r.in = second
	r.read()
	r.receive(letter{ID: "msg-1", Subject: "Hello"}, letter{ID: "msg-2", Headers: []string{"Precedence: bulk"}})
	r.in = first
	r.read()
	officeexttest.EraseOne(t, first, second, func(in *officeexttest.Installation) int {
		return r.number(`SELECT ((SELECT count(*) FROM {prefix}_mailboxes WHERE installation_id = $1) + (SELECT count(*) FROM {prefix}_threads WHERE installation_id = $1)
			+ (SELECT count(*) FROM {prefix}_messages WHERE installation_id = $1) + (SELECT count(*) FROM {prefix}_seen WHERE installation_id = $1)
			+ (SELECT count(*) FROM {prefix}_counts WHERE installation_id = $1))::int`, in.ID)
	})
}

func TestLargeFilesAndFilesOfficeRefuses_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "Files", Files: []attached{
		{Name: "two.pdf", Type: "application/pdf", Data: pdf(2_000_000)},
		{Name: "twelve.pdf", Type: "application/pdf", Data: pdf(12_000_000)},
		{Name: "nothing.txt", Type: "text/plain"},
		{Name: "logo.png", Type: "image/png", Data: bytes.Repeat([]byte("p"), smallImage-1), Inline: true},
		{Name: "screen.png", Type: "image/png", Data: bytes.Repeat([]byte("p"), smallImage), Inline: true},
	}})
	c := r.cards(1)[0]
	names := []string{}
	for _, f := range c.Files() {
		names = append(names, fmt.Sprintf("%s %d", f.Name, len(f.Data)))
	}
	if want := []string{"two.pdf 2000000", "twelve.pdf 12000000", "screen.png 10000"}; !slices.Equal(names, want) {
		t.Errorf("on the card: %q", names)
	}
	shown, _ := emails(t, c)
	left := []string{}
	for _, f := range shown[0].Files {
		left = append(left, f.Left)
	}
	if want := []string{"", "", leftEmpty, leftSmallImage, ""}; !slices.Equal(left, want) {
		t.Errorf("the panel says %q", left)
	}

	for code, want := range fileRefusals {
		r.office.Answer("office_add_item_file", func(json.RawMessage) (any, error) { return nil, errors.New(code + ": no") })
		r.receive(letter{ID: "msg-" + code, Subject: code, From: code + "@else.example", Files: []attached{{Name: "virus.exe", Type: "application/x-msdownload", Data: []byte("MZ")}}})
		cards := r.office.Cards()
		shown, _ := emails(t, cards[len(cards)-1])
		if len(shown) != 1 || !slices.Equal(shown[0].Files, []file{{Name: "virus.exe", Size: 2, Left: want}}) {
			t.Errorf("%s: the panel says %+v", code, shown)
		}
	}
}

func TestTwentyFilesAnEmail_Integration(t *testing.T) {
	r := installed(t)
	many := func(n int) (out []attached) {
		for i := range n {
			out = append(out, attached{Name: fmt.Sprintf("%02d.txt", i), Type: "application/octet-stream", Data: []byte("x")})
		}
		return out
	}
	for i, n := range []int{maxFiles, maxFiles + 1} {
		r.receive(letter{ID: fmt.Sprintf("msg-%d", n), Subject: "Files", Files: many(n)})
		c := r.cards(i + 1)[i]
		shown, _ := emails(t, c)
		last := shown[0].Files[len(shown[0].Files)-1]
		if len(c.Files()) != maxFiles || len(shown[0].Files) != n || (last.Left == leftTooMany) != (n > maxFiles) {
			t.Errorf("%d files: %d on the card, %d named, the last left for %q", n, len(c.Files()), len(shown[0].Files), last.Left)
		}
	}
}

func TestAnEmailOf25MB_Integration(t *testing.T) {
	r := installed(t)
	of := func(id string, size int) letter {
		l := letter{ID: id, Subject: "Big", Date: time.Now(), Files: []attached{{Name: "big.pdf", Type: "application/pdf", Data: pdf(1000)}}}
		l.Files[0].Data = pdf(1000 + size - len(l.String()))
		return l
	}
	r.receive(of("msg-1", mailinbox.MaxMessage), of("msg-2", mailinbox.MaxMessage+1))
	cards := r.cards(2)
	if f := cards[0].Files(); len(f) != 1 || len(f[0].Data) < 25_000_000 {
		t.Errorf("at the limit: %d files", len(f))
	}
	if d := cards[1].Description(); len(cards[1].Files()) != 0 || !strings.Contains(d, "This email is 26 MB; the limit is 25 MB. Open it in the mailbox.") {
		t.Errorf("over the limit: %q", d)
	}
	if shown, _ := emails(t, cards[1]); shown[0].TooLarge != mailinbox.MaxMessage+1 {
		t.Errorf("the panel says %d", shown[0].TooLarge)
	}
}

func TestAFullPanelLetsTheOldestGo_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-0", Subject: "Long", Text: "0"})
	const n = 25
	for i := 1; i <= n; i++ {
		r.mail.arrive(letter{ID: fmt.Sprintf("msg-%d", i), Text: fmt.Sprint(i, " ") + strings.Repeat("é ", 45_000), InReplyTo: fmt.Sprintf("msg-%d", i-1)}.String())
	}
	r.read()
	shown, gone := emails(t, r.cards(1)[0])
	if gone == 0 || len(shown)+gone != n+1 || !strings.HasPrefix(shown[len(shown)-1].Text, fmt.Sprint(n, " ")) || shown[0].N != gone+1 {
		t.Errorf("%d shown from the %dth, %d older", len(shown), shown[0].N, gone)
	}
}

func TestAPanelSomebodyElseFilledTakesTheEmail_Integration(t *testing.T) {
	r := installed(t)
	r.receive(letter{ID: "msg-1", Subject: "Hello", Text: strings.Repeat("a", 90_000)})
	posts := 0
	r.office.Answer("office_app_apply_ops", func(json.RawMessage) (any, error) {
		if posts++; posts == 1 {
			return nil, errors.New("invalid_argument: this app keeps at most 2097152 bytes")
		}
		return map[string]any{"version": 2}, nil
	})
	r.receive(letter{ID: "msg-2", Text: "More", InReplyTo: "msg-1"})
	if posts != 2 || r.number(`SELECT count(*) FROM {prefix}_messages WHERE done`) != 2 {
		t.Errorf("%d posts", posts)
	}
}

func TestSendATestMakesOneExample_Integration(t *testing.T) {
	r := installed(t)
	a := r.in.Test()
	c := r.cards(1)[0]
	if shown, _ := emails(t, c); !a.OK || a.CardID != c.ID || len(shown) != 1 || !strings.HasPrefix(c.Title(), "Example") {
		t.Errorf("%+v made %q with %d emails", a, c.Title(), len(shown))
	}
	r.office.Answer("office_list_boards", func(json.RawMessage) (any, error) { return map[string]any{"boards": []any{}}, nil })
	if a := r.in.Test(); a.OK || a.Problem == nil || !strings.Contains(a.Problem.Message["en"], "team") {
		t.Errorf("without a team: %+v", a)
	}
}
