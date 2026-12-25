package main

import (
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

const app = "ctoup_inbox_thread"

// The panel's limits. Office checks the first three from the app's manifest,
// ctoup_inbox_thread.json: the test of each holds them together.
const (
	maxPanelBytes   = 2 << 20
	maxText         = 100_000
	maxNamed        = 50
	maxSubject      = 500
	maxName         = 200
	maxHeaderID     = 998
	maxPanelEmails  = 1000
	panelRoom       = maxPanelBytes * 9 / 10
	panelRoomTight  = maxPanelBytes * 4 / 10
	elementOverhead = 200
)

// The types of the app's elements. Office tells the owner of a card about a new
// "message" only: "first" is the email that made the card.
const (
	typeFirst   = "first"
	typeMessage = "message"
	typeOlder   = "older"
	typeAnswer  = "answer"
	olderID     = "older"
)

type person struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

type file struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	// Left says why the file is not on the card.
	Left string `json:"left,omitempty"`
}

// element is an email in the panel. ReplyTo and MessageID are for who answers.
type element struct {
	Type      string `json:"type"`
	N         int    `json:"n"`
	At        string `json:"at"`
	From      person `json:"from"`
	ReplyTo   string `json:"replyTo,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Subject   string `json:"subject"`
	Text      string `json:"text"`
	Cut       bool   `json:"cut,omitempty"`
	TooLarge  int64  `json:"tooLarge,omitempty"`
	Files     []file `json:"files,omitempty"`
	MoreFiles int    `json:"moreFiles,omitempty"`
}

type older struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

func elementID(key string) string { return "m-" + key[:40] }

// elementOf shows the email; files is why each file is not on the card.
func elementOf(kind string, n int, m mailinbox.Mail, files []string) element {
	at := m.Date
	if now := time.Now(); at.IsZero() || at.After(now) {
		at = now
	}
	e := element{
		Type: kind, N: n, At: at.UTC().Format(time.RFC3339),
		From:    person{Name: oneLine(m.From.Name, maxName), Address: oneLine(m.From.Address, maxAddress)},
		Subject: oneLine(m.Subject, maxSubject),
	}
	e.Text, e.Cut = cut(clean(m.Text), maxText)
	if m.TooLarge {
		e.TooLarge = m.Size
	}
	if m.ReplyTo.Address != m.From.Address {
		e.ReplyTo = oneLine(m.ReplyTo.Address, maxAddress)
	}
	if utf8.RuneCountInString(m.MessageID) <= maxHeaderID && clean(m.MessageID) == m.MessageID {
		e.MessageID = m.MessageID
	}
	for i, a := range m.Attachments {
		if i == maxNamed {
			e.MoreFiles = len(m.Attachments) - i
			break
		}
		left := leftTooMany
		if i < len(files) {
			left = files[i]
		}
		e.Files = append(e.Files, file{Name: oneLine(a.Name, maxName), Size: a.Size, Left: left})
	}
	return e
}

func sizeOf(id string, e element) int {
	raw, _ := json.Marshal(e)
	return len(raw) + len(id) + elementOverhead
}

// makeRoom answers which of the emails in the panel, the oldest first, leave it
// for a new one of size bytes.
func makeRoom(in []shown, size, room int) (leave []shown) {
	total := size
	for _, m := range in {
		total += m.Bytes
	}
	left := len(in) + 1
	for _, m := range in {
		if total <= room && left <= maxPanelEmails {
			break
		}
		leave = append(leave, m)
		total -= m.Bytes
		left--
	}
	return leave
}

// maxOps is what Office takes in one post.
const maxOps = 20

// posts are the changes of the panel: what leaves, how many are gone, and the
// email last, so that nothing is announced before it is there.
func posts(id string, e element, leave []shown, gone int) [][]officeext.Op {
	var all [][]officeext.Op
	var ops []officeext.Op
	for _, m := range leave {
		if ops = append(ops, officeext.Del(m.id())); len(ops) == maxOps {
			all, ops = append(all, ops), nil
		}
	}
	last := []officeext.Op{officeext.Put(id, e)}
	if gone > 0 {
		last = append([]officeext.Op{officeext.Put(olderID, older{typeOlder, gone})}, last...)
	}
	if len(ops)+len(last) > maxOps {
		all, ops = append(all, ops), nil
	}
	return append(all, append(ops, last...))
}
