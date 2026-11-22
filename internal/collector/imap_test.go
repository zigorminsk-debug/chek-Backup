package collector

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/config"
)

// serveIMAP is a tiny scripted IMAP server: one mailbox with two messages.
func serveIMAP(t *testing.T, password string) (string, int, func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var commands []string
	body := []byte(withAttachment)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		fmt.Fprint(conn, "* OK Kerio Connect IMAP server ready\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			mu.Lock()
			commands = append(commands, line)
			mu.Unlock()
			f := strings.Fields(line)
			if len(f) < 2 {
				return
			}
			tag, cmd := f[0], strings.ToUpper(f[1])
			switch {
			case cmd == "LOGIN":
				if !strings.Contains(line, `"`+password+`"`) {
					fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] bad password\r\n", tag)
					continue
				}
				fmt.Fprintf(conn, "%s OK LOGIN completed\r\n", tag)
			case cmd == "EXAMINE":
				fmt.Fprint(conn, "* 57 EXISTS\r\n* 0 RECENT\r\n* OK [UIDVALIDITY 42] ok\r\n* OK [UIDNEXT 300] ok\r\n")
				fmt.Fprintf(conn, "%s OK [READ-ONLY] EXAMINE completed\r\n", tag)
			case cmd == "UID" && strings.EqualFold(f[2], "SEARCH"):
				fmt.Fprint(conn, "* SEARCH 201 202\r\n")
				fmt.Fprintf(conn, "%s OK SEARCH completed\r\n", tag)
			case cmd == "UID" && strings.Contains(strings.ToUpper(line), "BODY.PEEK"):
				uid := f[3]
				fmt.Fprintf(conn, "* 1 FETCH (UID %s BODY[] {%d}\r\n", uid, len(body))
				_, _ = conn.Write(body)
				fmt.Fprint(conn, ")\r\n")
				fmt.Fprintf(conn, "%s OK FETCH completed\r\n", tag)
			case cmd == "UID" && strings.EqualFold(f[2], "FETCH"):
				fmt.Fprint(conn, `* 1 FETCH (UID 201 FLAGS (\Seen) INTERNALDATE "21-Nov-2026 03:00:10 +0300" RFC822.SIZE 2048 `+
					`ENVELOPE ("Sat, 21 Nov 2026 03:00:00 +0300" "Backup completed" (("Veeam" NIL "backup" "csl.by")) NIL NIL `+
					`((NIL NIL "backup" "csl.by")) NIL NIL NIL "<1@csl.by>"))`+"\r\n")
				fmt.Fprint(conn, `* 2 FETCH (UID 202 FLAGS () INTERNALDATE "22-Nov-2026 03:00:10 +0300" RFC822.SIZE 4096 `+
					`ENVELOPE ("Sun, 22 Nov 2026 03:00:00 +0300" "Report" (("Veeam" NIL "backup" "csl.by")) NIL NIL `+
					`((NIL NIL "backup" "csl.by")) NIL NIL NIL "<2@csl.by>"))`+"\r\n")
				fmt.Fprintf(conn, "%s OK FETCH completed\r\n", tag)
			case cmd == "LOGOUT":
				fmt.Fprint(conn, "* BYE\r\n")
				fmt.Fprintf(conn, "%s OK LOGOUT completed\r\n", tag)
				return
			default:
				fmt.Fprintf(conn, "%s BAD unknown\r\n", tag)
			}
		}
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	return host, port, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), commands...)
	}
}

func imapConfig(t *testing.T, host string, port int, password string) *config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.IMAP.Host = host
	cfg.IMAP.Port = port
	cfg.IMAP.Mode = config.TLSNone
	cfg.IMAP.TimeoutSeconds = 5
	cfg.IMAP.Password = password // plain text is accepted by Config.Password
	return cfg
}

func TestCollectOverIMAP(t *testing.T) {
	host, port, commands := serveIMAP(t, "s3cret")
	c, err := New(imapConfig(t, host, port, "s3cret"), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	since := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	rep, err := c.WithNow(func() time.Time { return time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC) }).
		Collect(ctx, Options{Since: since, FetchBodies: true})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if rep.MailboxTotal != 57 || rep.UIDValidity != 42 {
		t.Errorf("статус папки: %d / %d", rep.MailboxTotal, rep.UIDValidity)
	}
	if len(rep.Messages) != 2 || rep.Messages[0].UID != 202 {
		t.Fatalf("письма: %+v", rep.Messages)
	}
	newest, oldest := rep.Messages[0], rep.Messages[1]
	if newest.Seen || !oldest.Seen || newest.Size != 4096 || newest.MessageID != "<2@csl.by>" {
		t.Errorf("поля письма: %+v", newest)
	}
	if newest.Class != "failure" || len(newest.Attachments) != 1 {
		t.Errorf("письмо 202: класс %q, вложения %+v", newest.Class, newest.Attachments)
	}
	if oldest.Class != "success" {
		t.Errorf("письмо 201: класс %q", oldest.Class)
	}
	if rep.Summary.Unread != 1 || rep.Summary.Success != 1 || rep.Summary.Failure != 1 {
		t.Errorf("итоги: %+v", rep.Summary)
	}
	joined := strings.Join(commands(), "\n")
	for _, want := range []string{`LOGIN "backup@csl.by" "s3cret"`, `EXAMINE "INBOX"`, "UID SEARCH SINCE 20-Nov-2026", "BODY.PEEK[]", "LOGOUT"} {
		if !strings.Contains(joined, want) {
			t.Errorf("сервер не получил %q, команды:\n%s", want, joined)
		}
	}
}

func TestCollectOverIMAPWrongPassword(t *testing.T) {
	host, port, _ := serveIMAP(t, "s3cret")
	c, err := New(imapConfig(t, host, port, "wrong"), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = c.Collect(ctx, Options{})
	if err == nil || !strings.Contains(err.Error(), "логин и пароль") {
		t.Fatalf("ожидали ошибку входа, получили %v", err)
	}
}
