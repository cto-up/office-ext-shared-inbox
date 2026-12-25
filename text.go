package main

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
)

// What Office takes of a card, in characters.
const (
	maxTitle       = 200
	maxDescription = 20_000
)

// clean leaves out what a reader cannot see and a stranger could use: control
// characters, marks that turn the direction of a text, and hidden letters.
// A Markdown link is taken apart, so that no text hides where it leads.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\t':
			return r
		case unicode.IsControl(r), unicode.Is(hidden, r):
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(strings.ReplaceAll(s, "](", "] ("))
}

// hidden keeps the joiners that emojis and some languages need.
var hidden = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x00AD, Hi: 0x00AD, Stride: 1}, {Lo: 0x061C, Hi: 0x061C, Stride: 1}, {Lo: 0x200B, Hi: 0x200B, Stride: 1},
		{Lo: 0x200E, Hi: 0x200F, Stride: 1}, {Lo: 0x2028, Hi: 0x202E, Stride: 1}, {Lo: 0x2060, Hi: 0x206F, Stride: 1},
		{Lo: 0xFEFF, Hi: 0xFEFF, Stride: 1},
	},
	R32:         []unicode.Range32{{Lo: 0xE0000, Hi: 0xE007F, Stride: 1}},
	LatinOffset: 1,
}

func oneLine(s string, limit int) string {
	s, _ = cut(strings.Join(strings.Fields(clean(s)), " "), limit)
	return s
}

// cut keeps limit characters at most, the last one "…" when some are left out.
func cut(s string, limit int) (string, bool) {
	n := 0
	at := len(s)
	for i := range s {
		if n == limit-1 {
			at = i
		}
		if n++; n > limit {
			return strings.TrimRight(s[:at], " \n") + "…", true
		}
	}
	return s, false
}

func sender(m mailinbox.Mail) string {
	if m.From.Address == "" {
		return "an address that cannot be read"
	}
	return oneLine(m.From.Address, maxAddress)
}

func title(m mailinbox.Mail) string {
	if t := oneLine(m.Subject, maxTitle); t != "" {
		return t
	}
	return oneLine("Email from "+sender(m), maxTitle)
}

var follows = map[string]string{
	followsEarlier: "This follows an earlier conversation.",
	followsOther:   "This follows an earlier conversation, and this address did not write in it. Check who writes before you answer.",
}

// refLabel comes before what finds a card again, at the end of its text.
const refLabel = "Ref "

// description is the first email's text. Who wrote it comes first, and what we
// say of it comes last, each on lines of its own.
func description(t thread, m mailinbox.Mail) string {
	head := "From " + sender(m)
	if said := follows[t.Follows]; said != "" {
		head += "\n" + said
	}
	foot := refLabel + t.Ref
	text := clean(m.Text)
	if m.TooLarge {
		text = tooLarge(m)
	}
	const between = "\n\n"
	room := maxDescription - len([]rune(head+between+between+foot))
	const said = "\n\nThe text is longer than a card holds: open the email in the mailbox for the rest."
	if short, isCut := cut(text, room); isCut {
		short, _ = cut(text, room-len(said))
		text = short + said
	}
	if text == "" {
		return head + between + foot
	}
	return head + between + text + between + foot
}

func tooLarge(m mailinbox.Mail) string {
	return fmt.Sprintf("This email is %d MB; the limit is %d MB. Open it in the mailbox.", (m.Size+1<<20-1)>>20, mailinbox.MaxMessage>>20)
}
