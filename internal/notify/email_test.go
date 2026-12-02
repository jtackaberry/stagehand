package notify

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

// fakeSMTP is a mail server with no TLS that offers the given AUTH mechanisms, recording what
// it's told.
type fakeSMTP struct {
	mechs string
	// cert, when set, has the server offer STARTTLS with it, and AUTH only once it's done.
	cert *tls.Certificate
	mu   sync.Mutex
	auth string // the decoded credentials, user and password joined by a colon
	rcpt []string
	data string
}

func (f *fakeSMTP) serve(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.session(c)
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func (f *fakeSMTP) session(c net.Conn) {
	defer func() { c.Close() }()
	r := bufio.NewReader(c)
	secure := f.cert == nil
	say := func(s string) { io.WriteString(c, s+"\r\n") }
	// A read that fails (the client hung up) ends the session.
	read := func() string {
		l, err := r.ReadString('\n')
		if err != nil {
			runtime.Goexit()
		}
		return strings.TrimRight(l, "\r\n")
	}
	decode := func(s string) string { b, _ := base64.StdEncoding.DecodeString(s); return string(b) }
	say("220 fake ESMTP")
	for {
		line := read()
		cmd := strings.ToUpper(strings.Fields(line + " x")[0])
		switch {
		case cmd == "EHLO":
			say("250-fake")
			if !secure {
				say("250 STARTTLS")
				continue
			}
			say("250 AUTH " + f.mechs)
		case cmd == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*f.cert}})
			if err := tc.Handshake(); err != nil {
				return
			}
			c, r, secure = tc, bufio.NewReader(tc), true
		case strings.HasPrefix(strings.ToUpper(line), "AUTH PLAIN"):
			parts := strings.SplitN(decode(strings.Fields(line)[2]), "\x00", 3)
			f.mu.Lock()
			f.auth = parts[1] + ":" + parts[2]
			f.mu.Unlock()
			say("235 ok")
		case strings.HasPrefix(strings.ToUpper(line), "AUTH LOGIN"):
			say("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
			user := decode(read())
			say("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
			pass := decode(read())
			f.mu.Lock()
			f.auth = user + ":" + pass
			f.mu.Unlock()
			say("235 ok")
		case cmd == "MAIL":
			say("250 ok")
		case cmd == "RCPT":
			f.mu.Lock()
			f.rcpt = append(f.rcpt, line)
			f.mu.Unlock()
			say("250 ok")
		case cmd == "DATA":
			say("354 go on")
			var b strings.Builder
			for l := read(); l != "."; l = read() {
				b.WriteString(l + "\n")
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("500 what")
		}
	}
}

func event() Event {
	s := &tv.Series{Name: "Some Show"}
	return Event{Kind: KindRetrieved, Items: []Item{{Series: s, Episodes: []*tv.Episode{
		{Season: 1, Episode: 2, Name: "Café", Airdate: "2026-06-01", Overview: "Things happen."},
		{Season: 1, Episode: 3, Name: "Later"},
	}}}}
}

// Logging in works over a connection with no TLS at all, by PLAIN or LOGIN, whichever the
// server offers, and the message lists the episodes and survives the trip in one piece.
func TestEmail(t *testing.T) {
	for _, mechs := range []string{"PLAIN LOGIN", "LOGIN"} {
		t.Run(mechs, func(t *testing.T) {
			f := &fakeSMTP{mechs: mechs}
			e, err := NewEmail(EmailOptions{Host: "127.0.0.1", Port: f.serve(t), Username: "me", Password: "pw",
				From: "Stagehand <stagehand@example.com>", To: []string{"a@example.com", "b@example.com"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Notify(context.Background(), event()); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.auth != "me:pw" || len(f.rcpt) != 2 {
				t.Errorf("auth %q, recipients %q", f.auth, f.rcpt)
			}
			msg, err := mail.ReadMessage(strings.NewReader(f.data))
			if err != nil {
				t.Fatal(err)
			}
			if got := msg.Header.Get("Subject"); got != "[stagehand] downloaded 2 episodes" {
				t.Errorf("subject %q", got)
			}
			body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"01: Some Show s01e02 Café", "02: Some Show s01e03 Later",
				"01: Some Show s01e02 Café (2026-06-01)\nThings happen."} {
				if !strings.Contains(string(body), want) {
					t.Errorf("body lacks %q:\n%s", want, body)
				}
			}
		})
	}
}

// A server that can't log in the way it's asked to says so.
func TestEmailUnsupportedAuth(t *testing.T) {
	f := &fakeSMTP{mechs: "CRAM-MD5"}
	e, err := NewEmail(EmailOptions{Host: "127.0.0.1", Port: f.serve(t), Username: "me", Password: "pw",
		From: "stagehand@example.com", To: []string{"a@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Notify(context.Background(), event()); err == nil || !strings.Contains(err.Error(), "PLAIN and LOGIN") {
		t.Errorf("Notify = %v, want it to say which mechanisms work", err)
	}
}

// STARTTLS checks the certificate unless told not to, and a certificate that fails the check
// fails the send rather than carrying on in the clear.
func TestEmailSTARTTLS(t *testing.T) {
	// httptest's certificate is self-signed, as a home relay's often is.
	srv := httptest.NewTLSServer(nil)
	cert := srv.TLS.Certificates[0]
	srv.Close()
	for _, verify := range []bool{true, false} {
		f := &fakeSMTP{mechs: "PLAIN", cert: &cert}
		e, err := NewEmail(EmailOptions{Host: "127.0.0.1", Port: f.serve(t), TLSVerify: verify, Username: "me",
			Password: "pw", From: "stagehand@example.com", To: []string{"a@example.com"}})
		if err != nil {
			t.Fatal(err)
		}
		err = e.Notify(context.Background(), event())
		f.mu.Lock()
		auth := f.auth
		f.mu.Unlock()
		switch {
		case verify && (err == nil || auth != ""):
			t.Errorf("verifying: Notify = %v, logged in as %q, want a certificate error before logging in", err, auth)
		case !verify && (err != nil || auth != "me:pw"):
			t.Errorf("not verifying: Notify = %v, logged in as %q", err, auth)
		}
	}
}
