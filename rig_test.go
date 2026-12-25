//go:debug x509usefallbackroots=1

package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/config"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/net/dns/dnsmessage"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

const (
	teamAddress = "support@acme.test"
	password    = "s3cret-Password"
	mailHost    = "mail.acme.test"
	supportTeam = "7c0e1f52-0f5c-4c39-9a53-3f2f8a4d1c11"
	testKey     = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff" // gitleaks:allow
)

// authority signs the certificates the tests trust, and only them.
var authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func TestMain(m *testing.M) {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tests"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	if raw := os.Getenv("INBOX_TEST_AUTHORITY"); raw != "" {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM([]byte(raw))
		x509.SetFallbackRoots(pool)
	} else {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		authority.cert, _ = x509.ParseCertificate(der)
		authority.key = key
		pool := x509.NewCertPool()
		pool.AddCert(authority.cert)
		x509.SetFallbackRoots(pool)
	}
	namesLeadHere()
	allowPrivate(true)
	if port := os.Getenv("INBOX_TEST_SERVICE"); port != "" {
		os.Exit(serviceAlone(port))
	}
	os.Exit(m.Run())
}

func allowPrivate(yes bool) {
	c := config.Current()
	c.Network.AllowPrivateMailHosts = yes
	config.Set(c)
}

// namesLeadHere has every name of a mail server lead to this machine.
func namesLeadHere() {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if q.Unpack(buf[:n]) != nil || len(q.Questions) == 0 {
				continue
			}
			a := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true, RecursionAvailable: true}, Questions: q.Questions}
			if name := q.Questions[0].Name; q.Questions[0].Type == dnsmessage.TypeA {
				a.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1},
					Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
				}}
			}
			raw, _ := a.Pack()
			_, _ = conn.WriteTo(raw, from)
		}
	}()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
}

func certificateFor(t testing.TB, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: names}
	der, err := x509.CreateCertificate(rand.Reader, template, authority.cert, &key.PublicKey, authority.key)
	must(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func freePort(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	must(t, err)
	return port
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// mailServer is an IMAP server on this machine, over real TLS.
type mailServer struct {
	t    testing.TB
	port int
	mem  *imapmemserver.Server
	box  *imapmemserver.User

	mu   sync.Mutex
	down bool
	// gate, when set, holds back each content asked for.
	gate func()
	// holder is the account a token opens; without it, only passwords do.
	holder func(token string) string
}

func newMailServer(t testing.TB) *mailServer {
	t.Helper()
	s := &mailServer{t: t, mem: imapmemserver.New()}
	s.box = s.account(teamAddress, password)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.down {
				return nil, nil, errors.New("down")
			}
			return gated{s.mem.NewSession(), s}, nil, nil
		},
		InsecureAuth: true, Logger: log.New(io.Discard, "", 0),
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificateFor(t, mailHost, microsoft, gmail)}, MinVersion: tls.VersionTLS12})
	must(t, err)
	s.port = ln.Addr().(*net.TCPAddr).Port
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return s
}

type gated struct {
	imapserver.Session
	s *mailServer
}

func (g gated) Fetch(w *imapserver.FetchWriter, set imap.NumSet, options *imap.FetchOptions) error {
	if len(options.BodySection) == 1 && options.BodySection[0].Specifier == imap.PartSpecifierNone {
		g.s.mu.Lock()
		gate := g.s.gate
		g.s.mu.Unlock()
		if gate != nil {
			gate()
		}
	}
	return g.Session.Fetch(w, set, options)
}

func (s *mailServer) account(address, password string) *imapmemserver.User {
	u := imapmemserver.NewUser(address, password)
	must(s.t, u.Create("INBOX", nil))
	must(s.t, u.Create("Support", nil))
	s.mem.AddUser(u)
	return u
}

func (s *mailServer) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

type literal struct{ *strings.Reader }

func (l literal) Size() int64 { return l.Reader.Size() }

func (s *mailServer) arrive(raws ...string) {
	s.t.Helper()
	for _, raw := range raws {
		s.arriveAt(time.Now(), raw)
	}
}

func (s *mailServer) arriveAt(at time.Time, raw string) {
	s.t.Helper()
	_, err := s.box.Append("INBOX", literal{strings.NewReader(raw)}, &imap.AppendOptions{Time: at})
	must(s.t, err)
}

// letter is an email to write; zero values are left out or made up.
type letter struct {
	ID, From, Subject, Text, InReplyTo, References string
	Date                                           time.Time
	Headers                                        []string
	Files                                          []attached
}

type attached struct {
	Name, Type string
	Data       []byte
	Inline     bool
}

func (l letter) String() string {
	if l.From == "" {
		l.From = "Lea Martin <lea@client.example>"
	}
	if l.Date.IsZero() {
		l.Date = time.Now()
	}
	var b strings.Builder
	head := func(name, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", name, value)
		}
	}
	bracket := func(id string) string {
		if id == "" {
			return ""
		}
		return "<" + id + ">"
	}
	head("From", l.From)
	head("To", teamAddress)
	head("Subject", l.Subject)
	head("Message-ID", bracket(l.ID))
	head("In-Reply-To", bracket(l.InReplyTo))
	head("References", bracket(l.References))
	head("Date", l.Date.Format(time.RFC1123Z))
	for _, h := range l.Headers {
		b.WriteString(h + "\r\n")
	}
	if len(l.Files) == 0 {
		b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n" + l.Text)
		return b.String()
	}
	b.WriteString("Content-Type: multipart/mixed; boundary=bbb\r\n\r\n--bbb\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + l.Text)
	for i, f := range l.Files {
		// The tests' files are ASCII, so that a size here is the size sent.
		fmt.Fprintf(&b, "\r\n--bbb\r\nContent-Type: %s\r\nContent-Disposition: attachment; filename=%q\r\n", f.Type, f.Name)
		if f.Inline {
			fmt.Fprintf(&b, "Content-ID: <part%d>\r\n", i)
		}
		b.WriteString("\r\n")
		b.Write(f.Data)
	}
	if l.inline() {
		b.WriteString("\r\n--bbb\r\nContent-Type: text/html\r\n\r\n")
		for i := range l.Files {
			fmt.Fprintf(&b, `<img src="cid:part%d">`, i)
		}
	}
	b.WriteString("\r\n--bbb--\r\n")
	return b.String()
}

func (l letter) inline() bool {
	for _, f := range l.Files {
		if f.Inline {
			return true
		}
	}
	return false
}

// openPostgres empties the schema of the tests' role, which is made as an
// extension's is.
func openPostgres(t testing.TB) *officeext.PostgresStore {
	t.Helper()
	dsn := os.Getenv("OFFICE_EXT_TEST_DSN")
	if dsn == "" {
		t.Skip("OFFICE_EXT_TEST_DSN is not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	must(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, `DO $$ DECLARE r record; BEGIN
		FOR r IN SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'ctoup\_inbox\_%' LOOP
			EXECUTE format('DROP TABLE %I CASCADE', r.tablename); END LOOP; END $$`)
	must(t, err)
	pg, err := officeext.OpenPostgres(ctx, officeext.PostgresConfig{URL: dsn, Key: testKey, Manifest: manifest, Migrations: migrations})
	must(t, err)
	t.Cleanup(pg.Close)
	return pg
}

// byHand reads a mailbox when the test says so.
type byHand struct {
	*inbox
	all chan *officeext.Installations
}

func (b byHand) Work(ctx context.Context, all *officeext.Installations) error {
	b.all <- all
	<-ctx.Done()
	return nil
}

type rig struct {
	t      *testing.T
	mail   *mailServer
	smtp   *smtpServer
	office *officeexttest.Office
	in     *officeexttest.Installation
	inbox  *inbox
	pg     *officeext.PostgresStore
	all    *officeext.Installations
	logs   *syncBuffer

	mu     sync.Mutex
	gone   map[string]bool
	listed []listedCard
}

type syncBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

func answers(change ...func(map[string]any)) map[string]any {
	s := map[string]any{"address": teamAddress, "password": password, "imapHost": mailHost, "smtpHost": smtpName}
	for _, c := range change {
		c(s)
	}
	return s
}

func noMX(context.Context, string) ([]*net.MX, error) { return nil, errors.New("no such domain") }

// newRig is the service on Postgres, with nothing installed. It checks at the
// end that no word of an email was written in a table or in a log.
func newRig(t *testing.T, opts ...officeexttest.Option) *rig {
	t.Helper()
	r := &rig{t: t, pg: openPostgres(t), mail: newMailServer(t), smtp: newSMTPServer(t), logs: &syncBuffer{}, gone: map[string]bool{}}
	db, err := openStore(r.pg)
	must(t, err)
	logger := slog.New(slog.NewJSONHandler(r.logs, nil))
	r.inbox = newInbox(db, logger)
	r.inbox.port, r.inbox.lookupMX, r.inbox.smtpPorts = r.mail.port, noMX, r.smtp.ports
	hand := byHand{r.inbox, make(chan *officeext.Installations, 1)}
	r.office = officeexttest.New(t, hand, "extension.json", append(opts, officeexttest.WithStore(r.pg), officeexttest.WithLogger(logger))...)
	r.all = <-hand.all
	r.office.Answer("office_list_boards", func(json.RawMessage) (any, error) {
		return map[string]any{"boards": []map[string]any{
			{"kind": "PRIVATE", "itemCount": 0}, {"kind": "TEAM", "teamId": supportTeam, "name": "Support", "itemCount": 0},
		}}, nil
	})
	r.office.Answer("office_get_item", func(raw json.RawMessage) (any, error) {
		var a struct{ ID string }
		_ = json.Unmarshal(raw, &a)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.gone[a.ID] {
			return nil, errors.New("not_found: this card does not exist, or you cannot open it")
		}
		return map[string]any{"id": a.ID}, nil
	})
	r.office.Answer("office_list_items", func(raw json.RawMessage) (any, error) {
		var a struct{ Query, Status string }
		_ = json.Unmarshal(raw, &a)
		r.mu.Lock()
		defer r.mu.Unlock()
		found := []map[string]string{}
		for _, c := range r.listed {
			if strings.Contains(strings.ToLower(c.text), strings.ToLower(a.Query)) && (a.Status == "" || a.Status == cmp.Or(c.status, "TODO")) {
				found = append(found, map[string]string{"id": c.id, "title": c.title})
			}
		}
		const most = 100
		return map[string]any{"items": found[:min(len(found), most)], "truncated": len(found) > most}, nil
	})
	t.Cleanup(r.noWordIsKept)
	t.Cleanup(r.panelsMatchTheApp)
	return r
}

// installed has taken its place in an empty mailbox.
func installed(t *testing.T, change ...func(map[string]any)) *rig {
	t.Helper()
	r := newRig(t)
	r.in = r.office.Install(answers(change...))
	r.read()
	return r
}

func (r *rig) remove(c *officeexttest.Card) {
	c.Delete()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone[c.ID] = true
}

type listedCard struct{ id, title, text, status string }

// list has office_list_items find the cards there are now.
func (r *rig) list() {
	listed := []listedCard{}
	for _, c := range r.office.Cards() {
		listed = append(listed, listedCard{c.ID, c.Title(), c.Description(), c.Status()})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listed = listed
}

func (r *rig) installation() officeext.Installation {
	r.t.Helper()
	list, err := r.all.List(r.t.Context())
	must(r.t, err)
	if len(list) == 0 {
		r.t.Fatal("nothing is installed")
	}
	return list[0]
}

func (r *rig) tryRead() string {
	r.t.Helper()
	r.list()
	reason, _ := r.inbox.read(r.t.Context(), r.installation())
	return reason
}

func (r *rig) read() {
	r.t.Helper()
	if reason := r.tryRead(); reason != "" {
		r.t.Fatalf("the mailbox was not read: %s\n%s", reason, r.logs)
	}
}

func (r *rig) receive(letters ...letter) {
	r.t.Helper()
	for _, l := range letters {
		r.mail.arrive(l.String())
	}
	r.read()
}

func (r *rig) cards(n int) []*officeexttest.Card {
	r.t.Helper()
	cards := r.office.Cards()
	if len(cards) != n {
		titles := []string{}
		for _, c := range cards {
			titles = append(titles, c.Title())
		}
		r.t.Fatalf("%d cards, want %d: %q\n%s", len(cards), n, titles, r.logs)
	}
	return cards
}

func (r *rig) sql(q string, args ...any) {
	r.t.Helper()
	_, err := r.pg.Pool().Exec(r.t.Context(), sql(q), args...)
	must(r.t, err)
}

func (r *rig) number(q string, args ...any) int {
	r.t.Helper()
	var n int
	must(r.t, r.pg.Pool().QueryRow(r.t.Context(), sql(q), args...).Scan(&n))
	return n
}

func (r *rig) counted(reason string) int {
	r.t.Helper()
	return r.number(`SELECT COALESCE(sum(n), 0)::int FROM {prefix}_counts WHERE reason = $1`, reason)
}

// emails are those a panel shows, the oldest first, and what older says.
func emails(t *testing.T, c *officeexttest.Card) (shown []element, gone int) {
	t.Helper()
	for _, id := range c.Panel(app).WrittenBy(officeexttest.Service) {
		raw, err := json.Marshal(c.Panel(app).Element(id))
		must(t, err)
		if id == olderID {
			var o older
			must(t, json.Unmarshal(raw, &o))
			gone = o.Count
			continue
		}
		var e element
		must(t, json.Unmarshal(raw, &e))
		shown = append(shown, e)
	}
	for i := range shown {
		for j := i + 1; j < len(shown); j++ {
			if shown[j].N < shown[i].N {
				shown[i], shown[j] = shown[j], shown[i]
			}
		}
	}
	return shown, gone
}

// words are in every email the tests check the tables and the logs for.
var words = []string{"lea@client.example", "client.example", "Lea Martin", "Martin", "offer.pdf", teamAddress, password, "order", "bob@", "msg-", "@acme.test", "bientôt"}

func (r *rig) noWordIsKept() {
	if r.t.Failed() {
		return
	}
	ctx := context.Background()
	rows, err := r.pg.Pool().Query(ctx, `SELECT tablename::text FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'ctoup\_inbox\_%'`)
	must(r.t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(r.t, err)
	if len(tables) != 12 {
		r.t.Errorf("tables %v", tables)
	}
	held := r.logs.String()
	for _, name := range tables {
		var all string
		must(r.t, r.pg.Pool().QueryRow(ctx, `SELECT COALESCE(string_agg(t::text, E'\n'), '') FROM `+name+` t`).Scan(&all))
		held += all
	}
	for _, w := range words {
		if strings.Contains(strings.ToLower(held), strings.ToLower(w)) {
			r.t.Errorf("%q is in a table or in a log", w)
		}
	}
}

// panelsMatchTheApp holds every panel to the app's own schemas and size, which
// the fake Office does not check.
func (r *rig) panelsMatchTheApp() {
	schemas, most := appManifest(r.t)
	for _, c := range r.office.Cards() {
		size := 2
		for _, id := range c.Panel(app).WrittenBy(officeexttest.Service) {
			el := c.Panel(app).Element(id)
			raw, err := json.Marshal(el)
			must(r.t, err)
			size += len(raw) + len(id) + 100
			v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			must(r.t, err)
			kind, _ := el["type"].(string)
			if s := schemas[kind]; s == nil {
				r.t.Errorf("%q is no type of the app", kind)
			} else if err := s.Validate(v); err != nil {
				r.t.Errorf("element %s: %v", id, err)
			}
		}
		if size > most {
			r.t.Errorf("a panel of %d bytes; the app keeps %d", size, most)
		}
	}
}

// appManifest is a copy of Office's service/apps/platform/ctoup_inbox_thread.json.
func appManifest(t testing.TB) (map[string]*jsonschema.Schema, int) {
	t.Helper()
	raw, err := os.ReadFile("testdata/ctoup_inbox_thread.json")
	must(t, err)
	var m struct {
		Key      string
		MaxBytes int
		Elements map[string]json.RawMessage
	}
	must(t, json.Unmarshal(raw, &m))
	if m.Key != app {
		t.Fatalf("the app is %s", m.Key)
	}
	out := map[string]*jsonschema.Schema{}
	c := jsonschema.NewCompiler()
	for kind, raw := range m.Elements {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		must(t, err)
		must(t, c.AddResource("app:///"+kind, doc))
		out[kind], err = c.Compile("app:///" + kind)
		must(t, err)
	}
	return out, m.MaxBytes
}

func pdf(size int) []byte {
	return append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("a"), size-9)...)
}

// AuthenticateMechanisms and Authenticate have a token open an account, as
// Microsoft 365 and Google do.
func (g gated) AuthenticateMechanisms() []string { return []string{"XOAUTH2"} }

func (g gated) Authenticate(mech string) (sasl.Server, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if mech != "XOAUTH2" || g.s.holder == nil {
		return nil, errors.New("no such mechanism")
	}
	return &tokenLogin{g: g, holder: g.s.holder}, nil
}

type tokenLogin struct {
	g       gated
	holder  func(string) string
	refused bool
}

func (l *tokenLogin) Next(response []byte) ([]byte, bool, error) {
	no := &imap.Error{Type: imap.StatusResponseTypeNo, Text: "AUTHENTICATE failed for " + teamAddress}
	if l.refused {
		return nil, false, no
	}
	if response == nil {
		return nil, false, nil
	}
	if user, token := xoauth2Of(string(response)); user != "" && l.holder(token) == user {
		return nil, true, l.g.Login(user, password)
	}
	l.refused = true
	return []byte(`{"status":"400","schemes":"Bearer"}`), false, nil
}

func xoauth2Of(response string) (user, token string) {
	p := strings.Split(response, "\x01")
	if len(p) != 4 || p[2] != "" || p[3] != "" {
		return "", ""
	}
	user, ok := strings.CutPrefix(p[0], "user=")
	token, isBearer := strings.CutPrefix(p[1], "auth=Bearer ")
	if !ok || !isBearer {
		return "", ""
	}
	return user, token
}
