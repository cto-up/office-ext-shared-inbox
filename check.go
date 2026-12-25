package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

// checkTime leaves the service the time to say what is wrong before the kit
// gives up on the call.
const checkTime = 15 * time.Second

// open gives do the mailbox, with its password or a token that works.
func (x *inbox) open(ctx context.Context, in officeext.Installation, s settings, host string, do func(mailinbox.Mailbox) error) error {
	box := mailinbox.Mailbox{Host: host, Port: x.port, User: s.Address, Folder: s.Folder}
	if !s.signedIn() {
		box.Secret = func(context.Context) (string, error) { return s.Password, nil }
		return do(box)
	}
	return withToken(ctx, in, s, func(err error) bool { return errors.Is(err, mailinbox.ErrLoginRefused) }, func(token string) error {
		box.Token = func(context.Context) (string, error) { return token, nil }
		return do(box)
	})
}

// withToken tries once more with a new token when the server refused the one
// it was given: an access taken back is then known at once.
func withToken(ctx context.Context, in officeext.Installation, s settings, refused func(error) bool, do func(token string) error) error {
	token, err := in.Token(ctx, s.Account)
	if err != nil {
		return err
	}
	if err = do(token); err == nil || !refused(err) {
		return err
	}
	if token, err = in.RenewToken(ctx, s.Account, token); err != nil {
		return err
	}
	return do(token)
}

// Check opens the mailbox, signs in where answers leave from without sending
// anything, and offers the servers and the folders.
func (x *inbox) Check(ctx context.Context, in officeext.Installation, raw json.RawMessage) (officeext.CheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	s, err := readSettings(raw)
	if err != nil {
		return officeext.CheckResult{}, err
	}
	host, err := x.host(ctx, s)
	if err != nil {
		return officeext.CheckResult{}, err
	}
	res := officeext.CheckResult{Choices: map[string][]officeext.Choice{"imapHost": {{Value: host}}}}
	var smtp string
	if mayAnswer(in) {
		if smtp, err = smtpHost(s, host); err != nil {
			return res, err
		}
		res.Choices["smtpHost"] = []officeext.Choice{{Value: smtp}}
	}
	var folders []string
	if err := x.open(ctx, in, s, host, func(box mailinbox.Mailbox) (err error) {
		folders, err = mailinbox.Folders(ctx, box)
		return err
	}); err != nil {
		return res, explain(reasonOf(err), host, s)
	}
	slices.Sort(folders)
	for _, f := range folders {
		if utf8.RuneCountInString(f) <= maxChoice {
			res.Choices["folder"] = append(res.Choices["folder"], officeext.Choice{Value: f})
		}
	}
	if !slices.ContainsFunc(folders, func(f string) bool {
		return f == s.Folder || s.Folder == defaultFolder && strings.EqualFold(f, s.Folder)
	}) {
		return res, explain(noFolder, host, s)
	}
	if smtp == "" {
		return res, nil
	}
	out, err := x.openSMTP(ctx, in, smtp, s)
	if err != nil {
		return res, explainSending(sendingReason(err), smtp, s)
	}
	out.close()
	return res, nil
}

// Why a mailbox is not read. Only these words are logged: what a server
// answers may repeat an address.
const (
	loginRefused = "login refused"
	signInAgain  = "sign in again"
	noFolder     = "no such folder"
	certificate  = "certificate refused"
	unreachable  = "unreachable"
	officeFails  = "office"
	leaseLost    = "another instance reads it"
	tooSlow      = "too slow"
)

func reasonOf(err error) string {
	var cert *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errLeaseLost):
		return leaseLost
	case errors.Is(err, errTooSlow):
		return tooSlow
	case errors.Is(err, mailinbox.ErrLater):
		return officeFails
	case errors.Is(err, officeext.ErrSignInAgain):
		return signInAgain
	case errors.Is(err, mailinbox.ErrNoFolder):
		return noFolder
	case errors.Is(err, mailinbox.ErrLoginRefused):
		return loginRefused
	case errors.As(err, &cert):
		return certificate
	}
	return unreachable
}

// explain says the same of a server that does not answer and of one inside our
// own network, so that nobody can map it from here.
func explain(reason, host string, s settings) officeext.Problem {
	switch {
	case reason == signInAgain:
		return problem("account",
			"The access to this mailbox was taken back at its provider. Sign in again.",
			"L'accès à cette boîte a été retiré chez son fournisseur. Reconnectez-vous.")
	case reason == loginRefused && s.signedIn():
		return problem("account",
			host+" refused this mailbox, though you signed in. An administrator of your provider has to allow IMAP for it.",
			host+" a refusé cette boîte, alors que vous êtes connecté. Un administrateur de votre fournisseur doit y autoriser IMAP.")
	}
	switch reason {
	case loginRefused:
		return problem("password",
			host+" refused this address and this password. Type the password of the mailbox itself; if you sign in with a code too, make a password for an application at your provider.",
			host+" a refusé cette adresse et ce mot de passe. Tapez celui de la boîte elle-même ; si vous vous connectez aussi avec un code, créez un mot de passe d'application chez votre fournisseur.")
	case noFolder:
		return problem("folder", "This mailbox has no such folder. Choose one of the list.", "Cette boîte n'a pas ce dossier. Choisissez-en un dans la liste.")
	case certificate:
		return problem("imapHost",
			host+" did not prove that it is this server. Check its name with your provider.",
			host+" n'a pas prouvé qu'il est bien ce serveur. Vérifiez son nom chez votre fournisseur.")
	}
	return problem("imapHost",
		host+" does not answer as a mail server (IMAP, port 993). Check its name, or try again in a few minutes.",
		host+" ne répond pas comme un serveur de messagerie (IMAP, port 993). Vérifiez son nom, ou réessayez dans quelques minutes.")
}

// explainSending is explain, of the server answers leave from.
func explainSending(reason, host string, s settings) officeext.Problem {
	if reason == reasonLogin && s.signedIn() {
		return problem("account",
			host+" refused to send, though the mailbox opens. An administrator of your provider has to allow it: at Microsoft, it is Authenticated SMTP, for this mailbox.",
			host+" a refusé l'envoi, alors que la boîte s'ouvre. Un administrateur de votre fournisseur doit l'autoriser : chez Microsoft, c'est « SMTP authentifié », pour cette boîte.")
	}
	switch reason {
	case reasonLogin:
		return problem("password",
			host+" refused this address and this password for sending, though they open the mailbox. Your provider may ask to allow it, or for another server.",
			host+" a refusé cette adresse et ce mot de passe pour l'envoi, alors qu'ils ouvrent la boîte. Votre fournisseur demande peut-être de l'autoriser, ou un autre serveur.")
	case reasonCertificate:
		return problem("smtpHost",
			host+" did not prove that it is this server, or offers no protected connection. Check its name with your provider.",
			host+" n'a pas prouvé qu'il est bien ce serveur, ou n'offre pas de connexion protégée. Vérifiez son nom chez votre fournisseur.")
	}
	return problem("smtpHost",
		host+" does not answer as a server that sends emails (SMTP, port 465 or 587). Check its name, or try again in a few minutes.",
		host+" ne répond pas comme un serveur d'envoi (SMTP, port 465 ou 587). Vérifiez son nom, ou réessayez dans quelques minutes.")
}
