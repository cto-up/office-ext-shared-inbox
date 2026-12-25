package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

func from(address, name string) mailinbox.Mail {
	return mailinbox.Mail{From: mail.Address{Name: name, Address: address}}
}

func TestAStrangersTextCannotPassForSomethingElse(t *testing.T) {
	for in, want := range map[string]string{
		"[Your invoice](https://evil.example)": "[Your invoice] (https://evil.example)",
		"@[Ana](user:ana) look":                "@[Ana] (user:ana) look",
		"abc\u202Efdp.exe":                     "abcfdp.exe",
		"a\u200Bb\u2066c\uFEFF":                "abc",
		"do\U000E0041\U000E0042 it":            "do it",
		"nul\x00 bell\x07":                     "nul bell",
		"line\r\nnext\tcol":                    "line\nnext\tcol",
		"👩\u200d👧 family":                      "👩\u200d👧 family",
		"bad \xff byte":                        "bad \uFFFD byte",
	} {
		if got := clean(in); got != want {
			t.Errorf("%q became %q, not %q", in, got, want)
		}
	}
	if got := title(mailinbox.Mail{Subject: "One\nFrom boss@acme.test\r\n two"}); got != "One From boss@acme.test two" {
		t.Errorf("title %q", got)
	}
	d := description(thread{Ref: "ABC"}, from("lea@client.example", "Boss <boss@acme.test>"))
	if d != "From lea@client.example\n\nRef ABC" {
		t.Errorf("a name passes for an address: %q", d)
	}
	if got := title(from("lea@client.example", "")); got != "Email from lea@client.example" {
		t.Errorf("no subject gives %q", got)
	}
}

func TestATitleAndADescriptionAtTheirLimits(t *testing.T) {
	for size, want := range map[int]string{maxTitle: strings.Repeat("é", maxTitle), maxTitle + 1: strings.Repeat("é", maxTitle-1) + "…"} {
		if got := title(mailinbox.Mail{Subject: strings.Repeat("é", size)}); got != want {
			t.Errorf("a subject of %d became %d characters", size, utf8.RuneCountInString(got))
		}
	}
	for _, follows := range []string{"", followsEarlier, followsOther} {
		th := thread{Ref: "ABCDEFGHIJ", Follows: follows}
		m := from("lea@client.example", "")
		room := maxDescription - utf8.RuneCountInString(description(th, m)) - 2
		m.Text = strings.Repeat("é", room)
		if d := description(th, m); utf8.RuneCountInString(d) != maxDescription || strings.Contains(d, "longer than a card") {
			t.Errorf("at the limit: %d characters", utf8.RuneCountInString(d))
		}
		m.Text += "é"
		d := description(th, m)
		if n := utf8.RuneCountInString(d); n > maxDescription || !strings.Contains(d, "longer than a card holds") || !strings.HasSuffix(d, "Ref ABCDEFGHIJ") {
			t.Errorf("over the limit: %d characters, ending %q", n, d[len(d)-120:])
		}
	}
}

func TestThePanelsLimitsAreTheApps(t *testing.T) {
	schemas, most := appManifest(t)
	if most != maxPanelBytes {
		t.Errorf("the app keeps %d bytes, not %d", most, maxPanelBytes)
	}
	m := mailinbox.Mail{
		From: mail.Address{Name: strings.Repeat("n", maxName+1), Address: strings.Repeat("a", maxAddress-9) + "@test.com"}, ReplyTo: mail.Address{Address: "else@test.com"},
		MessageID: strings.Repeat("i", maxHeaderID), Subject: strings.Repeat("s", maxSubject+1), Text: strings.Repeat("é", maxText), Size: 1,
	}
	for range maxNamed + 1 {
		m.Attachments = append(m.Attachments, attachment{Name: strings.Repeat("f", maxName), Size: 1})
	}
	check := func(e element) {
		t.Helper()
		raw, err := json.Marshal(e)
		must(t, err)
		var v any
		must(t, json.Unmarshal(raw, &v))
		must(t, schemas[e.Type].Validate(v))
	}
	e := elementOf(typeMessage, 1, m, nil)
	check(e)
	if e.Cut || e.MessageID == "" || len(e.Files) != maxNamed || e.MoreFiles != 1 || e.Files[0].Left != leftTooMany {
		t.Errorf("at the limits: cut %v, %d files and %d more", e.Cut, len(e.Files), e.MoreFiles)
	}
	m.Text, m.MessageID, m.TooLarge = m.Text+"é", m.MessageID+"i", true
	if e = elementOf(typeFirst, 1, m, nil); !e.Cut || e.MessageID != "" || e.TooLarge != 1 {
		t.Errorf("over the limits: cut %v, identifier of %d", e.Cut, len(e.MessageID))
	}
	check(e)
	if e.Cut = true; utf8.RuneCountInString(e.Text) != maxText {
		t.Errorf("a text cut to %d characters", utf8.RuneCountInString(e.Text))
	}
}

func TestTheOldestLeaveAFullPanel(t *testing.T) {
	in := []shown{{Key: "a", Bytes: 40}, {Key: "b", Bytes: 30}, {Key: "c", Bytes: 20}}
	for size, want := range map[int]int{10: 0, 11: 1, 50: 1, 51: 2, 100: 3} {
		if got := makeRoom(in, size, 100); len(got) != want {
			t.Errorf("%d bytes more push %d out, not %d", size, len(got), want)
		}
	}
	many := make([]shown, maxPanelEmails)
	if n := len(makeRoom(many[1:], 0, 100)); n != 0 {
		t.Errorf("the panel takes %d emails; %d left it", maxPanelEmails, n)
	}
	if n := len(makeRoom(many, 0, 100)); n != 1 {
		t.Errorf("one email over the limit pushes %d out", n)
	}

	leave := make([]shown, 45)
	for i := range leave {
		leave[i].Key = strings.Repeat("0", 64)
	}
	all := posts("m-x", element{}, leave, 45)
	ops := 0
	for _, p := range all {
		if len(p) > maxOps {
			t.Errorf("a post of %d ops", len(p))
		}
		ops += len(p)
	}
	last := all[len(all)-1]
	if ops != 47 || last[len(last)-1].ID != "m-x" || last[len(last)-2].ID != olderID {
		t.Errorf("%d ops in %d posts, the last %v", ops, len(all), last[len(last)-1].ID)
	}
	for n := range 2*maxOps + 1 {
		for _, p := range posts("m-x", element{}, leave[:n], n) {
			if len(p) > maxOps || len(p) == 0 {
				t.Errorf("%d leave: a post of %d ops", n, len(p))
			}
		}
	}
}

func TestSettingsAtTheirLimits(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	for _, c := range []struct {
		key   string
		value func(int) string
		limit int
	}{
		{"address", func(n int) string { return long(n-7) + "@ex.com" }, maxAddress},
		{"password", long, maxPassword},
		{"imapHost", func(n int) string { return strings.Repeat("a.", (n-2)/2) + "co" }, maxChoice},
		{"folder", long, maxChoice},
		{"smtpHost", func(n int) string { return strings.Repeat("a.", (n-2)/2) + "co" }, maxChoice},
	} {
		try := func(n int) error {
			raw, _ := json.Marshal(answers(func(s map[string]any) { s[c.key] = c.value(n) }))
			_, err := readSettings(raw)
			return err
		}
		if err := try(c.limit); err != nil {
			t.Errorf("%s at its limit: %v", c.key, err)
		}
		over := c.limit + 1
		if strings.HasSuffix(c.key, "Host") {
			over++
		}
		var p officeext.Problem
		if err := try(over); !errors.As(err, &p) || p.Field != c.key || p.Message["fr"] == "" || !strings.Contains(p.Message["en"], "limit") {
			t.Errorf("%s over its limit: %v", c.key, err)
		}
	}
	for key, values := range map[string][]string{
		"address":  {"", "lea", "Lea <lea@client.example>"},
		"password": {""},
		"imapHost": {"10.0.0.1", "[::1]", "localhost", "mail.acme.test:25", "mail.acme.test/x", "-a.test", "a b.test"},
	} {
		for _, v := range values {
			raw, _ := json.Marshal(answers(func(s map[string]any) { s[key] = v }))
			var p officeext.Problem
			if _, err := readSettings(raw); !errors.As(err, &p) || p.Field != key {
				t.Errorf("%s %q: %v", key, v, err)
			}
		}
	}
}

func TestCommonProvidersAreFoundFromTheAddress(t *testing.T) {
	x := &inbox{}
	for mx, want := range map[string]string{
		"mta-gw.infomaniak.ch.": "mail.infomaniak.com", "aspmx.l.google.com.": "imap.gmail.com", "mx1.mail.ovh.net.": "ssl0.ovh.net",
		"spool.mail.gandi.net.": "mail.gandi.net", "acme-com.mail.protection.outlook.com.": "", "mx.unknown.example.": "", "notinfomaniak.ch.": "",
	} {
		x.lookupMX = func(_ context.Context, domain string) ([]*net.MX, error) {
			if domain != "acme.test" {
				t.Errorf("asked for %q", domain)
			}
			return []*net.MX{{Host: mx}}, nil
		}
		got, err := x.host(t.Context(), settings{Address: teamAddress})
		if got != want || (want == "") != (err != nil) {
			t.Errorf("%s gives %q, %v", mx, got, err)
		}
	}
	if got, _ := x.host(t.Context(), settings{Address: teamAddress, IMAPHost: mailHost}); got != mailHost {
		t.Errorf("the server typed is replaced by %q", got)
	}
}

func TestTheWaitGrowsAndEnds(t *testing.T) {
	for _, c := range []struct {
		failures int
		reason   string
		want     time.Duration
	}{{1, officeFails, pollEvery}, {3, officeFails, 4 * pollEvery}, {100, officeFails, maxWait}, {100, unreachable, maxWait}, {100, loginRefused, maxWaitRefused}} {
		if got := wait(pollEvery, c.failures, c.reason); got != c.want {
			t.Errorf("%d times %s: %v, not %v", c.failures, c.reason, got, c.want)
		}
	}
}
