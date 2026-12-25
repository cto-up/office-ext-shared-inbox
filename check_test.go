package main

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func values(choices []officeext.Choice) (out []string) {
	for _, c := range choices {
		out = append(out, c.Value)
	}
	return out
}

func TestCheckSaysWhatIsWrong(t *testing.T) {
	mail := newMailServer(t)
	x := newInbox(nil, discard())
	x.port, x.lookupMX = mail.port, func(context.Context, string) ([]*net.MX, error) {
		return []*net.MX{{Host: "mta-gw.infomaniak.ch."}}, nil
	}
	x.smtpPorts = newSMTPServer(t).ports
	in := officeexttest.New(t, byHand{x, make(chan *officeext.Installations, 1)}, "extension.json").Draft()

	for name, c := range map[string]struct {
		change         func(map[string]any)
		field, en, fr  string
		offersMailHost bool
	}{
		"works":    {func(map[string]any) {}, "", "", "", true},
		"inbox":    {func(s map[string]any) { s["folder"] = "inbox" }, "", "", "", true},
		"password": {func(s map[string]any) { s["password"] = "wrong" }, "password", "refused this address and this password", "a refusé cette adresse", true},
		"address":  {func(s map[string]any) { s["address"] = "nobody@acme.test" }, "password", "refused this address and this password", "a refusé", true},
		"folder":   {func(s map[string]any) { s["folder"] = "Clients" }, "folder", "no such folder", "n'a pas ce dossier", true},
		"name":     {func(s map[string]any) { s["imapHost"] = "imap.acme.test" }, "imapHost", "did not prove that it is this server", "n'a pas prouvé", false},
	} {
		a := in.Check(answers(c.change))
		if c.field == "" {
			if !a.OK || !slices.Equal(values(a.Choices["folder"]), []string{"INBOX", "Support"}) {
				t.Errorf("%s: %+v, choices %v", name, a.Problem, a.Choices)
			}
			continue
		}
		if a.OK || a.Problem == nil || a.Problem.Field != c.field || !strings.Contains(a.Problem.Message["en"], c.en) || !strings.Contains(a.Problem.Message["fr"], c.fr) {
			t.Errorf("%s: %+v", name, a.Problem)
		}
		if c.offersMailHost != slices.Equal(values(a.Choices["imapHost"]), []string{mailHost}) {
			t.Errorf("%s: offers the servers %v", name, a.Choices["imapHost"])
		}
	}

	a := in.Check(answers(func(s map[string]any) { delete(s, "imapHost") }))
	if a.OK || !slices.Equal(values(a.Choices["imapHost"]), []string{"mail.infomaniak.com"}) || a.Problem.Field != "imapHost" {
		t.Errorf("Infomaniak's server is not filled in: %+v %v", a.Problem, a.Choices)
	}
}

// What leads into our own network, what does not answer and what is no mail
// server read the same.
func TestCheckRevealsNothingOfOurNetwork(t *testing.T) {
	mail := newMailServer(t)
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	closed := silent.Addr().(*net.TCPAddr).Port
	must(t, silent.Close())
	web, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificateFor(t, mailHost, smtpName)}})
	must(t, err)
	t.Cleanup(func() { _ = web.Close() })
	go func() {
		for {
			conn, err := web.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			_ = conn.Close()
		}
	}()

	x := newInbox(nil, discard())
	x.lookupMX, x.smtpPorts = noMX, newSMTPServer(t).ports
	in := officeexttest.New(t, byHand{x, make(chan *officeext.Installations, 1)}, "extension.json").Draft()
	said := map[string]bool{}
	for port, private := range map[int]bool{closed: true, web.Addr().(*net.TCPAddr).Port: true, mail.port: false} {
		allowPrivate(private)
		x.port = port
		a := in.Check(answers())
		if a.OK || a.Problem == nil || a.Problem.Field != "imapHost" || strings.Contains(a.Problem.Message["en"], "127.") {
			t.Errorf("port %d: %+v", port, a.Problem)
			continue
		}
		said[a.Problem.Message["en"]] = true
	}
	allowPrivate(true)
	if len(said) != 1 {
		t.Errorf("the answers tell them apart: %v", said)
	}

	x.port, said = mail.port, map[string]bool{}
	for _, port := range []int{closed, web.Addr().(*net.TCPAddr).Port} {
		x.smtpPorts = [2]int{port, port}
		a := in.Check(answers())
		if a.OK || a.Problem == nil || a.Problem.Field != "smtpHost" || strings.Contains(a.Problem.Message["en"], "127.") {
			t.Errorf("sending by port %d: %+v", port, a.Problem)
			continue
		}
		said[a.Problem.Message["en"]] = true
	}
	if len(said) != 1 {
		t.Errorf("the answers tell them apart: %v", said)
	}
}
