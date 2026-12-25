package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/egress"
	officeext "github.com/cto-up/office-ext-go"
)

const (
	// answerTime is how long the mail server has to take an email it was given
	// whole, and stepTime for all that comes before.
	answerTime = 2 * time.Minute
	stepTime   = 45 * time.Second
	// reachTime is short: a port that is filtered never answers.
	reachTime = 5 * time.Second
	// maxSaid is what is read of a mail server in one conversation.
	maxSaid = 256 << 10
)

// submission are the ports a mailbox sends by: TLS from the first byte, else
// STARTTLS, which is then required.
var submission = [2]int{465, 587}

var errNoTLS = errors.New("the server does not offer a protected connection")

// refusal is the mail server's own no: nothing left.
type refusal struct {
	step string
	code int
}

func (r *refusal) Error() string { return fmt.Sprintf("refused at %s: %d", r.step, r.code) }

// said keeps the code of what the server answered, never its words: they may
// repeat an address.
func said(step string, err error) error {
	var no *textproto.Error
	if errors.As(err, &no) {
		return &refusal{step, no.Code}
	}
	return err
}

// The steps of a conversation, for a refusal.
const (
	stepHello     = "hello"
	stepLogin     = "login"
	stepSender    = "sender"
	stepRecipient = "recipient"
	stepText      = "text"
)

// outbound is a signed-in SMTP conversation. The end of its context closes it.
type outbound struct {
	conn   net.Conn
	client *smtp.Client
	stop   func() bool
}

// openSMTP signs in as the mailbox and sends nothing.
func (x *inbox) openSMTP(ctx context.Context, in officeext.Installation, host string, s settings) (o *outbound, err error) {
	if !s.signedIn() {
		return x.signInSMTP(ctx, host, s, "")
	}
	err = withToken(ctx, in, s, func(err error) bool { return sendingReason(err) == reasonLogin }, func(token string) (err error) {
		o, err = x.signInSMTP(ctx, host, s, token)
		return err
	})
	return o, err
}

func (x *inbox) signInSMTP(ctx context.Context, host string, s settings, token string) (*outbound, error) {
	conn, direct, err := x.dialSMTP(ctx, host)
	if err != nil {
		return nil, err
	}
	o := &outbound{conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}
	o.within(ctx, stepTime)
	if err := o.signIn(ctx, host, direct, s, token); err != nil {
		o.close()
		return nil, err
	}
	return o, nil
}

func (x *inbox) dialSMTP(ctx context.Context, host string) (conn net.Conn, direct bool, err error) {
	d := egress.MailDialer()
	d.Timeout = reachTime
	for i, port := range x.smtpPorts {
		conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			return &measured{conn, maxSaid}, i == 0, nil
		}
	}
	return nil, false, fmt.Errorf("reach the mail server: %w", err)
}

func (o *outbound) signIn(ctx context.Context, host string, direct bool, s settings, token string) error {
	secure := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	conn := o.conn
	if direct {
		t := tls.Client(o.conn, secure)
		if err := t.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = t
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return said(stepHello, err)
	}
	o.client = c
	if err := c.Hello(s.Address[strings.LastIndex(s.Address, "@")+1:]); err != nil {
		return said(stepHello, err)
	}
	if !direct {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errNoTLS
		}
		if err := c.StartTLS(secure); err != nil {
			return said(stepHello, err)
		}
	}
	if ok, _ := c.Extension("AUTH"); !ok {
		return &refusal{stepLogin, 504}
	}
	return said(stepLogin, c.Auth(login(c, host, s, token)))
}

// login prefers PLAIN: some servers offer LOGIN alone.
func login(c *smtp.Client, host string, s settings, token string) smtp.Auth {
	if token != "" {
		return tokenAuth{s.Address, token}
	}
	if _, offered := c.Extension("AUTH"); !strings.Contains(offered, "PLAIN") && strings.Contains(offered, "LOGIN") {
		return &loginAuth{answers: []string{s.Address, s.Password}}
	}
	return smtp.PlainAuth("", s.Address, s.Password, host)
}

// tokenAuth is XOAUTH2, of Microsoft 365 and Google.
type tokenAuth struct{ user, token string }

func (a tokenAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errNoTLS
	}
	return "XOAUTH2", []byte("user=" + a.user + "\x01auth=Bearer " + a.token + "\x01\x01"), nil
}

// Next answers the reason of a refusal with an empty line: only then does the
// server say no.
func (a tokenAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	return []byte{}, nil
}

type loginAuth struct{ answers []string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errNoTLS
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if len(a.answers) == 0 {
		return nil, errors.New("the server asks for more than an address and a password")
	}
	answer := a.answers[0]
	a.answers = a.answers[1:]
	return []byte(answer), nil
}

func (o *outbound) within(ctx context.Context, d time.Duration) {
	at := time.Now().Add(d)
	if end, ok := ctx.Deadline(); ok && end.Before(at) {
		at = end
	}
	_ = o.conn.SetDeadline(at)
}

// address says who writes and to whom. The server may still refuse the text.
func (o *outbound) address(from, to string) error {
	if err := o.client.Mail(from); err != nil {
		return said(stepSender, err)
	}
	return said(stepRecipient, o.client.Rcpt(to))
}

// errUnsure: the email was given whole and nothing was answered. Nobody knows
// whether it left.
var errUnsure = errors.New("the mail server did not say whether it took the email")

// give hands the email over. Its error is errUnsure from the moment the server
// may have it whole, unless it says no.
func (o *outbound) give(raw []byte) error {
	_ = o.conn.SetDeadline(time.Now().Add(stepTime))
	w, err := o.client.Data()
	if err != nil {
		return said(stepText, err)
	}
	// Without its last line, which Close writes, a server drops the email.
	if _, err := w.Write(raw); err != nil {
		return said(stepText, err)
	}
	_ = o.conn.SetDeadline(time.Now().Add(answerTime))
	if err := w.Close(); err != nil {
		if no := (*refusal)(nil); errors.As(said(stepText, err), &no) {
			return no
		}
		return errUnsure
	}
	return nil
}

// keepOn has the end of the context no longer cut the conversation: the email
// is about to be given.
func (o *outbound) keepOn() bool { return o.stop() }

func (o *outbound) close() {
	o.stop()
	if o.client != nil {
		_ = o.conn.SetDeadline(time.Now().Add(reachTime))
		_ = o.client.Quit()
	}
	_ = o.conn.Close()
}

// measured ends a server that never stops talking.
type measured struct {
	net.Conn
	left int
}

func (m *measured) Read(p []byte) (int, error) {
	if m.left <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := m.Conn.Read(p[:min(len(p), m.left)])
	m.left -= n
	return n, err
}
