package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

type signInRig struct {
	*rig
	provider *officeexttest.Provider
}

func newSignInRig(t *testing.T, key string) signInRig {
	t.Helper()
	p := officeexttest.NewProvider(t, key, teamAddress)
	r := signInRig{newRig(t, officeexttest.WithProviders(p.Config(signInScopes[key]...))), p}
	r.mail.set(func() { r.mail.holder = p.AccountOf })
	r.smtp.set(func() { r.smtp.holder = p.AccountOf })
	return r
}

// signedInAnswers are the settings of who typed the address, then signed in.
func signedInAnswers(account any) map[string]any {
	return map[string]any{"address": teamAddress, "account": account}
}

func TestSigningInOpensReadsAndSends_Integration(t *testing.T) {
	for key, hosts := range map[string][2]string{"microsoft": {microsoft, "smtp.office365.com"}, "google": {gmail, "smtp.gmail.com"}} {
		t.Run(key, func(t *testing.T) {
			r := &answerRig{rig: newSignInRig(t, key).rig}
			r.in = r.office.Draft()
			settings := signedInAnswers(r.in.SignIn("account", key, teamAddress))
			if a := r.in.Check(settings); !a.OK {
				t.Fatalf("the check: %+v", a.Problem)
			}
			if a := r.in.Configure(settings); !a.OK {
				t.Fatalf("saved: %+v", a.Problem)
			}
			r.read()
			r.receive(letter{ID: "msg-1", Subject: "My order", Text: "Where is my order?"})
			r.card = r.cards(1)[0]
			if n := r.number(`SELECT count(*)::int FROM {prefix}_mailboxes WHERE host = $1 AND smtp = $2`, hosts[0], hosts[1]); n != 1 {
				t.Errorf("not read and sent by %v", hosts)
			}
			r.write(anaWrites, toSend())
			r.send()
			r.is("sent", "")
			if got := r.left(1)[0]; !strings.Contains(got.From, teamAddress) {
				t.Errorf("sent as %s", got.From)
			}
		})
	}
}

func TestAnAccessTakenBackIsSaidAndNothingIsLost_Integration(t *testing.T) {
	r := newSignInRig(t, "microsoft")
	r.in = r.office.Draft()
	r.in.Configure(signedInAnswers(r.signIn()))
	r.read()
	r.receive(letter{ID: "msg-1", Subject: "Before", Text: "Hello"})

	r.provider.Revoke()
	r.mail.arrive(letter{ID: "msg-2", Subject: "Meanwhile", Text: "Hello"}.String(), letter{ID: "msg-3", Subject: "Meanwhile too", Text: "Hello"}.String())
	if reason := r.tryRead(); reason != signInAgain {
		t.Fatalf("reason %q\n%s", reason, r.logs)
	}
	if again := r.in.SignInState("").Again; len(again) != 1 || again[0] != "account" {
		t.Errorf("to sign in again: %v", again)
	}
	keep := signedInAnswers(officeexttest.Keep)
	if a := r.in.Check(keep); a.OK || a.Problem.Field != "account" || !strings.Contains(a.Problem.Message["en"], "Sign in again") {
		t.Errorf("a check says %+v", a)
	}
	r.sql(`UPDATE {prefix}_mailboxes SET failing_since = now() - interval '11 minutes'`)
	r.tryRead()
	told := r.cards(2)
	if text := told[0].Description() + told[1].Description(); !strings.Contains(text, "Sign in again") {
		t.Errorf("no card says it: %s", text)
	}

	r.in.Configure(signedInAnswers(r.signIn()))
	if again := r.in.SignInState("").Again; len(again) != 0 {
		t.Errorf("still to sign in again: %v", again)
	}
	r.read()
	r.read()
	count := map[string]int{}
	for _, c := range r.cards(4) {
		count[c.Title()]++
	}
	if count["Before"] != 1 || count["Meanwhile"] != 1 || count["Meanwhile too"] != 1 {
		t.Errorf("the cards are %v", count)
	}
}

func (r signInRig) signIn() map[string]any {
	r.t.Helper()
	return r.in.SignIn("account", "microsoft", teamAddress)
}

func TestATokenTheServerRefusesIsRenewedOnce_Integration(t *testing.T) {
	r := newSignInRig(t, "microsoft")
	r.in = r.office.Draft()
	r.in.Configure(signedInAnswers(r.signIn()))
	r.read()
	before, refuse := r.provider.Renewals(), true
	r.mail.set(func() {
		r.mail.holder = func(token string) string {
			if refuse {
				refuse = false
				return ""
			}
			return r.provider.AccountOf(token)
		}
	})
	r.read()
	if n := r.provider.Renewals() - before; n != 1 {
		t.Errorf("renewed %d times", n)
	}
	r.mail.set(func() { r.mail.holder = func(string) string { return "" } })
	if reason := r.tryRead(); reason != loginRefused {
		t.Errorf("a mailbox without IMAP reads as %q", reason)
	}
	if a := r.in.Check(signedInAnswers(officeexttest.Keep)); a.OK || a.Problem.Field != "account" || !strings.Contains(a.Problem.Message["en"], "allow IMAP") {
		t.Errorf("its check says %+v", a)
	}
}

func TestSigningInAsAnotherAddressIsRefusedWithBoth_Integration(t *testing.T) {
	r := newSignInRig(t, "microsoft")
	r.in = r.office.Draft()
	r.provider.SignsInAs("ana@acme.test")
	account, problem := r.in.TrySignIn("account", "microsoft", teamAddress)
	if problem == nil {
		a := r.in.Check(signedInAnswers(account))
		if a.OK {
			t.Fatal("another address was taken")
		}
		problem = a.Problem
	}
	if m := problem.Message["en"]; problem.Field != "account" || !strings.Contains(m, "ana@acme.test") || !strings.Contains(m, teamAddress) {
		t.Errorf("it says %+v", problem)
	}
}

func TestAnInstallationWithAPasswordGoesOnThenSignsIn_Integration(t *testing.T) {
	r := newSignInRig(t, "google")
	typed := func(password any) map[string]any {
		return answers(func(s map[string]any) {
			s["password"], s["imapHost"], s["smtpHost"] = password, gmail, "smtp.gmail.com"
		})
	}
	arrives := func(id string) { r.mail.arrive(letter{ID: id, Subject: id, Text: "Hello"}.String()) }
	r.in = r.office.InstallVersion("1.2.0", typed(password))
	r.read()
	arrives("msg-1")
	if a := r.in.Update("1.3.0", typed(officeexttest.Keep)); !a.OK {
		t.Fatalf("the update: %+v", a.Problem)
	}
	r.read()
	r.cards(1)
	if state := r.in.SignInState(""); len(state.Again) != 0 || len(state.Providers) != 1 {
		t.Errorf("one with a password is offered %+v", state)
	}

	arrives("msg-2")
	r.in.Configure(signedInAnswers(r.in.SignIn("account", "google", teamAddress)))
	r.read()
	r.cards(2)
}

func TestWhichWayToSignIn(t *testing.T) {
	ref := officeext.SignedIn{ID: "0b5a2f7e-6d0f-4a51-9d7e-0f4f1f8f3a11", Provider: "microsoft", Account: "Support@ACME.test"}
	for name, c := range map[string]struct {
		account  officeext.SignedIn
		password string
		field    string
	}{
		"a password":                  {password: password},
		"a sign-in, its case ignored": {account: ref},
		"both, the sign-in is used":   {account: ref, password: password},
		"neither":                     {field: "password"},
		"another address":             {account: officeext.SignedIn{ID: ref.ID, Provider: "microsoft", Account: strings.Repeat("x", 300) + "@acme.test"}, field: "account"},
	} {
		raw, _ := json.Marshal(map[string]any{"address": teamAddress, "account": c.account, "password": c.password, "imapHost": mailHost, "smtpHost": smtpName})
		s, err := readSettings(raw)
		p := problemOf(t, err)
		if p.Field != c.field {
			t.Errorf("%s: %+v", name, p)
		}
		for _, m := range p.Message {
			if len([]rune(m)) > 300 {
				t.Errorf("%s: a problem of %d characters", name, len([]rune(m)))
			}
		}
		if err != nil {
			continue
		}
		host, err := newInbox(nil, nil).host(t.Context(), s)
		smtp, _ := smtpHost(s, host)
		if want := map[bool][2]string{true: {microsoft, "smtp.office365.com"}, false: {mailHost, smtpName}}[s.signedIn()]; err != nil || host != want[0] || smtp != want[1] {
			t.Errorf("%s: read at %s, sent by %s, %v", name, host, smtp, err)
		}
	}
}

func problemOf(t *testing.T, err error) (p officeext.Problem) {
	t.Helper()
	if err != nil && !errors.As(err, &p) {
		t.Fatalf("not a problem: %v", err)
	}
	return p
}
