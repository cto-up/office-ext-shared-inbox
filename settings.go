package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	maxAddress  = 254
	maxPassword = 200
	// maxChoice is Office's limit for a value it offers, which the server and
	// the folder are.
	maxChoice     = 200
	defaultFolder = "INBOX"
)

type settings struct {
	Address string `json:"address"`
	// Account is whom an administrator signed in as at Microsoft or Google. With
	// it, the password and the servers typed are not used: the token goes to
	// that provider's own servers only.
	Account  officeext.SignedIn `json:"account"`
	Password string             `json:"password"`
	IMAPHost string             `json:"imapHost"`
	Folder   string             `json:"folder"`
	SMTPHost string             `json:"smtpHost"`
}

func (s settings) signedIn() bool { return s.Account.ID != "" }

// source tells one folder of one mailbox from another, without its address.
func (s settings) source() string {
	host := s.IMAPHost
	if s.signedIn() {
		host = signInHosts[s.Account.Provider]
	}
	sum := sha256.Sum256([]byte(strings.ToLower(s.Address) + "\n" + strings.ToLower(host) + "\n" + s.Folder))
	return hex.EncodeToString(sum[:])
}

func problem(field, en, fr string) officeext.Problem {
	return officeext.Problem{Field: field, Message: officeext.Text{"en": en, "fr": fr}}
}

var hostRe = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

func readSettings(raw json.RawMessage) (settings, error) {
	var s settings
	if json.Unmarshal(raw, &s) != nil {
		return s, errors.New("the settings are not those of this extension")
	}
	s.Address, s.IMAPHost, s.SMTPHost = strings.TrimSpace(s.Address), strings.TrimSpace(s.IMAPHost), strings.TrimSpace(s.SMTPHost)
	// INBOX is the one name whose capitals do not count.
	if s.Folder == "" || strings.EqualFold(s.Folder, defaultFolder) {
		s.Folder = defaultFolder
	}
	for _, f := range []struct {
		key, value string
		limit      int
	}{{"address", s.Address, maxAddress}, {"password", s.Password, maxPassword}, {"imapHost", s.IMAPHost, maxChoice}, {"folder", s.Folder, maxChoice}, {"smtpHost", s.SMTPHost, maxChoice}} {
		if n := utf8.RuneCountInString(f.value); n > f.limit {
			return s, problem(f.key,
				fmt.Sprintf("This is %d characters; the limit is %d. Shorten it.", n, f.limit),
				fmt.Sprintf("Cela fait %d caractères ; la limite est de %d. Raccourcissez-le.", n, f.limit))
		}
	}
	if a, err := mail.ParseAddress(s.Address); err != nil || a.Address != s.Address {
		return s, problem("address", "Type an email address, such as support@example.com.", "Tapez une adresse email, comme support@example.com.")
	}
	if s.signedIn() && !strings.EqualFold(s.Account.Account, s.Address) {
		return s, problem("account",
			"You signed in as "+clip(s.Account.Account)+", and the team's address is "+clip(s.Address)+". Sign in as that address.",
			"Vous êtes connecté en tant que "+clip(s.Account.Account)+", et l'adresse de l'équipe est "+clip(s.Address)+". Connectez-vous avec cette adresse.")
	}
	if !s.signedIn() && s.Password == "" {
		return s, problem("password", "Sign in above, or type the password of this mailbox.", "Connectez-vous ci-dessus, ou tapez le mot de passe de cette boîte.")
	}
	for _, h := range []struct{ key, host string }{{"imapHost", s.IMAPHost}, {"smtpHost", s.SMTPHost}} {
		if h.host != "" && !hostRe.MatchString(h.host) {
			return s, problem(h.key, "Type the server's name only, such as mail.example.com.", "Tapez seulement le nom du serveur, comme mail.example.com.")
		}
	}
	return s, nil
}

// clip has two addresses fit in one problem.
func clip(address string) string {
	const most = 80
	if r := []rune(address); len(r) > most {
		return string(r[:most-1]) + "…"
	}
	return address
}

// provider is a common one, known by the end of the name of the server that
// receives the mail of a domain.
type provider struct{ mx, imap, smtp string }

var providers = []provider{
	{"infomaniak.ch", "mail.infomaniak.com", "mail.infomaniak.com"},
	{"infomaniak.com", "mail.infomaniak.com", "mail.infomaniak.com"},
	{"google.com", gmail, "smtp.gmail.com"},
	{"googlemail.com", gmail, "smtp.gmail.com"},
	{"ovh.net", "ssl0.ovh.net", "ssl0.ovh.net"},
	{"gandi.net", "mail.gandi.net", "mail.gandi.net"},
	{"messagingengine.com", "imap.fastmail.com", "smtp.fastmail.com"},
	{"outlook.com", microsoft, "smtp.office365.com"},
}

// gmail keeps a copy of what is sent through it by itself.
const gmail = "imap.gmail.com"

// microsoft no longer opens a mailbox with a password, and keeps a copy too.
const microsoft = "outlook.office365.com"

// signInHosts are where the mailbox of an account is read, by its provider.
var signInHosts = map[string]string{"microsoft": microsoft, "google": gmail}

// signInScopes are what is asked of each provider: read by IMAP, send by SMTP.
// Google has no smaller scope for either.
var signInScopes = map[string][]string{
	"microsoft": {"https://outlook.office.com/IMAP.AccessAsUser.All", "https://outlook.office.com/SMTP.Send"},
	"google":    {"https://mail.google.com/"},
}

type mxLookup func(ctx context.Context, domain string) ([]*net.MX, error)

// findHost is the mail server of a common provider, or "".
func findHost(ctx context.Context, lookup mxLookup, address string) string {
	domain := address[strings.LastIndex(address, "@")+1:]
	servers, err := lookup(ctx, domain)
	if err != nil {
		return ""
	}
	for _, mx := range servers {
		name := strings.ToLower(strings.TrimSuffix(mx.Host, "."))
		i := slices.IndexFunc(providers, func(p provider) bool { return name == p.mx || strings.HasSuffix(name, "."+p.mx) })
		if i >= 0 {
			return providers[i].imap
		}
	}
	return ""
}

// host is where to read the mailbox: that of the provider they signed in at,
// what was typed, else what is found.
func (x *inbox) host(ctx context.Context, s settings) (string, error) {
	if s.signedIn() {
		if host := signInHosts[s.Account.Provider]; host != "" {
			return host, nil
		}
		return "", errors.New("signed in at a provider this service does not know")
	}
	host := s.IMAPHost
	if host == "" {
		host = findHost(ctx, x.lookupMX, s.Address)
	}
	switch strings.ToLower(host) {
	case "":
		return "", problem("imapHost",
			"Type the name of your mail server: it could not be found from the address. Your provider gives it under IMAP.",
			"Tapez le nom de votre serveur de messagerie : il n'a pas été trouvé à partir de l'adresse. Votre fournisseur l'indique sous IMAP.")
	case microsoft:
		return "", problem("account",
			"Microsoft does not let an application open a mailbox with a password. Sign in with Microsoft. If that is not offered, use an address of another provider.",
			"Microsoft ne laisse pas une application ouvrir une boîte avec un mot de passe. Connectez-vous avec Microsoft. Si ce n'est pas proposé, utilisez une adresse d'un autre fournisseur.")
	}
	return host, nil
}

// smtpHost is where answers leave from: what was typed, else that of a common
// provider, known by where the mailbox is read.
func smtpHost(s settings, imap string) (string, error) {
	if s.SMTPHost != "" && !s.signedIn() {
		return s.SMTPHost, nil
	}
	if i := slices.IndexFunc(providers, func(p provider) bool { return p.imap == strings.ToLower(imap) && p.smtp != "" }); i >= 0 {
		return providers[i].smtp, nil
	}
	return "", problem("smtpHost",
		"Type the name of the server that sends your emails: it could not be found from the address. Your provider gives it under SMTP.",
		"Tapez le nom du serveur qui envoie vos emails : il n'a pas été trouvé à partir de l'adresse. Votre fournisseur l'indique sous SMTP.")
}
