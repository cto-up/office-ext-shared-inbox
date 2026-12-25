package main

import (
	"bytes"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"

	gomail "github.com/emersion/go-message/mail"
)

// maxReferences is how many identifiers an answer carries: the first of the
// conversation and the last ones, as RFC 5322 has it.
const maxReferences = 20

// letterOut is an answer, ready to be written.
type letterOut struct {
	From      string
	To        mail.Address
	Subject   string
	ID        string
	InReplyTo string
	// References are the conversation's identifiers, the oldest first.
	References []string
	Text       string
}

// idRe is what an identifier may be in a header of ours: a client's email holds
// any text there.
var idRe = regexp.MustCompile(`^[!-;=?-~]{1,500}$`)

var replyRe = regexp.MustCompile(`(?i)^\s*(re|r[ée]p|aw|sv)\s*:`)

func answerSubject(s string) string {
	s = oneLine(s, maxSubject)
	switch {
	case s == "":
		return "Re: (no subject)"
	case replyRe.MatchString(s):
		return s
	}
	return "Re: " + s
}

func references(ids []string) []string {
	var kept []string
	for _, id := range ids {
		if idRe.MatchString(id) {
			kept = append(kept, id)
		}
	}
	if len(kept) > maxReferences {
		kept = append(kept[:1:1], lastOf(kept, maxReferences-1)...)
	}
	return kept
}

// plain is the text as it was typed, less what no keyboard types.
func plain(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.ToValidUTF8(s, "\uFFFD"))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func (l letterOut) write(at time.Time) ([]byte, error) {
	var h gomail.Header
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	h.Set("Mime-Version", "1.0")
	if refs := references(l.References); len(refs) > 0 {
		h.SetMsgIDList("References", refs)
	}
	if idRe.MatchString(l.InReplyTo) {
		h.SetMsgIDList("In-Reply-To", []string{l.InReplyTo})
	}
	h.SetMessageID(l.ID)
	h.SetDate(at)
	h.SetSubject(answerSubject(l.Subject))
	h.SetAddressList("To", []*gomail.Address{{Name: oneLine(l.To.Name, maxName), Address: l.To.Address}})
	h.SetAddressList("From", []*gomail.Address{{Address: l.From}})

	var b bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&b, h)
	if err != nil {
		return nil, fmt.Errorf("write the answer: %w", err)
	}
	if _, err := w.Write([]byte(strings.TrimRight(plain(l.Text), "\n") + "\n")); err != nil {
		return nil, fmt.Errorf("write the answer: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("write the answer: %w", err)
	}
	return b.Bytes(), nil
}
