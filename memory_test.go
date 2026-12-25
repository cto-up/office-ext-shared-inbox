package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/cto-up/core-lib/pkg/shared/mailer/mailinbox"
	officeext "github.com/cto-up/office-ext-go"
)

// serviceAlone is the service in a process of its own, for its memory to be
// that of its container.
func serviceAlone(port string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	cfg, err := officeext.ConfigFromEnv(ctx, manifest, migrations...)
	if err == nil {
		log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
		cfg.Logger = log
		var db *store
		if db, err = openStore(cfg.Store); err == nil {
			x := newInbox(db, log)
			x.every = 100 * time.Millisecond
			x.port, _ = strconv.Atoi(port)
			err = officeext.Serve(ctx, cfg, x)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// containerMemory is that of compose.yml.
const containerMemory = 256 << 20

func TestMemoryStaysUnderTheContainers_Integration(t *testing.T) {
	pg := openPostgres(t)
	db, err := openStore(pg)
	must(t, err)
	mail := newMailServer(t)
	office := httptest.NewServer(http.HandlerFunc(anOfficeThatForgets))
	t.Cleanup(office.Close)

	largest := heavyLetters()
	send := make([]func(raw string), len(largest))
	for i := range largest {
		address := fmt.Sprintf("team%d@acme.test", i)
		raw, _ := json.Marshal(map[string]string{"address": address, "password": password, "imapHost": mailHost})
		s, err := readSettings(raw)
		must(t, err)
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		must(t, pg.Save(t.Context(), officeext.Record{ID: id, Version: "1.0.0", OfficeURL: office.URL, Key: "key", SigningSecret: "secret"}))
		must(t, pg.SaveSettings(t.Context(), id, "1.0.0", raw))
		must(t, db.configure(t.Context(), id, s.source(), mailHost, ""))
		box := mail.account(address, password)
		send[i] = func(raw string) {
			_, err := box.Append("INBOX", literal{strings.NewReader(raw)}, &imap.AppendOptions{Time: time.Now()})
			must(t, err)
		}
	}

	logs := &syncBuffer{}
	service := exec.CommandContext(t.Context(), os.Args[0])
	service.Stderr = logs
	service.Env = append(os.Environ(),
		"INBOX_TEST_SERVICE="+strconv.Itoa(mail.port),
		"INBOX_TEST_AUTHORITY="+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.cert.Raw})),
		"OFFICE_EXT_DEV=1", "OFFICE_URL="+office.URL, "PORT="+freePort(t), "DATABASE_URL="+os.Getenv("OFFICE_EXT_TEST_DSN"), "ENCRYPTION_KEY="+testKey,
		// As in the Dockerfile.
		"GOMEMLIMIT=140MiB",
	)
	must(t, service.Start())

	count := func(q string) (n int) {
		must(t, pg.Pool().QueryRow(t.Context(), sql(q)).Scan(&n))
		return n
	}
	until(t, func() bool {
		return count(`SELECT count(*) FROM {prefix}_mailboxes WHERE uid_validity > 0`) == len(largest)
	})
	for i, raw := range largest {
		send[i](raw)
	}
	until(t, func() bool { return count(`SELECT count(*) FROM {prefix}_messages WHERE done`) == len(largest) })
	most := int64(0)
	if runtime.GOOS == "linux" {
		most = peakOnLinux(t, service.Process.Pid)
	}
	must(t, service.Process.Signal(syscall.SIGTERM))
	if err := service.Wait(); err != nil {
		t.Fatalf("the service: %v\n%s", err, logs)
	}
	if runtime.GOOS != "linux" {
		most = service.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
	}
	t.Logf("the most memory held: %d MiB, with %d emails of 25 MB at once", most>>20, len(largest))
	if most >= containerMemory {
		t.Errorf("%d MiB; the container has %d", most>>20, containerMemory>>20)
	}
}

// peakOnLinux is the most memory a running process held. Linux's Maxrss is not
// that: it starts from the peak of the process that started it, here the test
// with its emails.
func peakOnLinux(t *testing.T, pid int) int64 {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	must(t, err)
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "VmHWM:" {
			kib, err := strconv.ParseInt(f[1], 10, 64)
			must(t, err)
			return kib << 10
		}
	}
	t.Fatal("no VmHWM in the status of the service")
	return 0
}

// heavyLetters are emails of the largest size taken, each heavy in its way.
func heavyLetters() []string {
	const head = "From: a@client.example\r\nMessage-ID: <msg-%d>\r\nSubject: Large\r\nDate: Thu, 24 Dec 2026 10:00:00 +0000\r\n"
	fill := func(start, piece, end string) string {
		return start + strings.Repeat(piece, (mailinbox.MaxMessage-len(start)-len(end))/len(piece)) + end
	}
	file := "Content-Type: multipart/mixed; boundary=bbb\r\n\r\n--bbb\r\nContent-Type: text/plain\r\n\r\nHello\r\n--bbb\r\n" +
		"Content-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"a.pdf\"\r\n"
	line := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("%PDF-1.7 a file ", 4)[:57])) + "\r\n"
	return []string{
		fill(fmt.Sprintf(head, 1)+file+"\r\n", strings.Repeat("a", 76)+"\r\n", "--bbb--\r\n"),
		fill(fmt.Sprintf(head, 2)+file+"Content-Transfer-Encoding: base64\r\n\r\n", line, "--bbb--\r\n"),
		fill(fmt.Sprintf(head, 3)+"Content-Type: text/html\r\n\r\n", "<p>Hello &amp; <b>thank you</b></p>\r\n", ""),
		fill(fmt.Sprintf(head, 4)+"Content-Type: text/plain\r\n\r\n", "Hello, and thank you\r\n", ""),
	}
}

// anOfficeThatForgets answers each tool and keeps nothing: this process holds
// the mail server too.
func anOfficeThatForgets(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
		return
	}
	var call struct{ Params struct{ Name string } }
	_ = json.NewDecoder(r.Body).Decode(&call)
	answer := map[string]any{
		"office_list_boards":     map[string]any{"boards": []map[string]string{{"kind": "TEAM", "teamId": supportTeam, "name": "Support"}}},
		"office_create_item":     map[string]string{"id": rand.Text()},
		"office_start_item_file": map[string]string{"uploadUrl": "http://" + r.Host + "/upload"},
		"office_app_apply_ops":   map[string]int{"version": 1},
	}[call.Params.Name]
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"structuredContent": answer}})
}
