package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// EmailName is the email notifier's name in notifiers.enabled.
const EmailName = "email"

// emailTimeout bounds a whole send, from connecting to the server accepting the message.
const emailTimeout = 30 * time.Second

// EmailOptions configure the email notifier.
type EmailOptions struct {
	Host string
	Port int
	// TLS speaks TLS from the first byte, as on port 465. Without it, the connection is
	// upgraded with STARTTLS when the server offers it, and carries on in the clear when it
	// doesn't.
	TLS bool
	// TLSVerify checks the server's certificate, for either kind of TLS. Off, any certificate
	// is accepted, which still encrypts but no longer proves who's at the other end.
	TLSVerify bool
	// Username and Password log in, when set.
	Username, Password string
	From               string
	To                 []string
}

// Email sends a plain text message listing what arrived.
type Email struct {
	opts EmailOptions
	from *mail.Address
	to   []*mail.Address
}

// NewEmail builds an email notifier, checking the addresses.
func NewEmail(opts EmailOptions) (*Email, error) {
	if opts.Host == "" {
		return nil, errors.New("notify: email needs a host (notifiers.email.host)")
	}
	from, err := mail.ParseAddress(opts.From)
	if err != nil {
		return nil, fmt.Errorf("notify: email from %q: %w", opts.From, err)
	}
	if len(opts.To) == 0 {
		return nil, errors.New("notify: email needs someone to send to (notifiers.email.to)")
	}
	e := &Email{opts: opts, from: from}
	for _, to := range opts.To {
		a, err := mail.ParseAddress(to)
		if err != nil {
			return nil, fmt.Errorf("notify: email to %q: %w", to, err)
		}
		e.to = append(e.to, a)
	}
	return e, nil
}

func (e *Email) Name() string { return EmailName }

// Notify mails a summary of the event: a numbered list of the episodes, then the same list with
// when each aired and what it's about.
func (e *Email) Notify(ctx context.Context, ev Event) error {
	subject, body := e.compose(ev)
	if subject == "" {
		return nil
	}
	msg, err := e.message(subject, body)
	if err != nil {
		return err
	}
	if err := e.send(ctx, msg); err != nil {
		return fmt.Errorf("email: %w", err)
	}
	log.Info("email sent", "to", e.opts.To, "subject", subject)
	return nil
}

func (e *Email) compose(ev Event) (subject, body string) {
	if ev.Kind == KindTest {
		return "[stagehand] test notification", ev.Message + "\n"
	}
	n := ev.Episodes()
	if n == 0 {
		return "", ""
	}
	subject = fmt.Sprintf("[stagehand] downloaded %d episodes", n)
	if n == 1 {
		subject = "[stagehand] downloaded 1 episode"
	}
	var summary, overview strings.Builder
	summary.WriteString("Summary of Episodes\n")
	overview.WriteString("\nOverview of Episodes\n")
	i := 0
	for _, it := range ev.Items {
		sched := it.Series.Schedule()
		for _, ep := range it.Episodes {
			i++
			line := fmt.Sprintf("%02d: %s %s %s", i, it.Series.Name, ep.Code(), ep.Name)
			summary.WriteString(strings.TrimSpace(line) + "\n")
			aired := ep.Airdate
			// A time only when one is known: with no air time, AirTime would offer midnight.
			if at, ok := ep.AirTime(sched, time.Local); ok && (ep.AirsAt != nil || it.Series.Airtime != "") {
				aired = at.In(time.Local).Format("2006-01-02 15:04")
			}
			if aired != "" {
				line += " (" + aired + ")"
			}
			overview.WriteString(strings.TrimSpace(line) + "\n")
			if ep.Overview != "" {
				overview.WriteString(ep.Overview + "\n")
			}
			overview.WriteString("\n")
		}
	}
	return subject, summary.String() + overview.String()
}

// message builds the message as it goes on the wire. The body is quoted-printable, which any
// server takes, so titles in any language survive without depending on 8BITMIME.
func (e *Email) message(subject, body string) ([]byte, error) {
	var b bytes.Buffer
	to := make([]string, len(e.to))
	for i, a := range e.to {
		to[i] = a.String()
	}
	id := make([]byte, 12)
	rand.Read(id)
	domain := e.from.Address[strings.LastIndex(e.from.Address, "@")+1:]
	for _, h := range [][2]string{
		{"From", e.from.String()},
		{"To", strings.Join(to, ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", subject)},
		{"Date", time.Now().Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + "@" + domain + ">"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
	} {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("\r\n")
	w := quotedprintable.NewWriter(&b)
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	if _, err := w.Write([]byte(body)); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (e *Email) send(ctx context.Context, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, emailTimeout)
	defer cancel()
	addr := net.JoinHostPort(e.opts.Host, strconv.Itoa(e.opts.Port))
	tlsConfig := &tls.Config{ServerName: e.opts.Host, InsecureSkipVerify: !e.opts.TLSVerify}
	var conn net.Conn
	var err error
	if e.opts.TLS {
		conn, err = (&tls.Dialer{Config: tlsConfig}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	// A server that stops answering mid-conversation is cut off when the send's time is up, or
	// at once when the send is cancelled.
	if d, ok := ctx.Deadline(); ok {
		conn.SetDeadline(d)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()
	c, err := smtp.NewClient(conn, e.opts.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if err := c.Hello(helloName()); err != nil {
		return err
	}
	if !e.opts.TLS {
		if ok, _ := c.Extension("STARTTLS"); ok {
			// A certificate that fails the check fails the send, rather than falling back to
			// the clear, since a server offering TLS that can't be trusted is no better than
			// one that can't be reached. tls_verify off is for servers known to have such a
			// certificate.
			if err := c.StartTLS(tlsConfig); err != nil {
				return fmt.Errorf("STARTTLS: %w (notifiers.email.tls_verify off accepts any certificate)", err)
			}
		} else {
			log.Debug("the mail server doesn't offer STARTTLS, carrying on without it", "host", e.opts.Host)
		}
	}
	if e.opts.Username != "" {
		_, mechs := c.Extension("AUTH")
		auth, err := chooseAuth(mechs, e.opts.Username, e.opts.Password)
		if err != nil {
			return err
		}
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(e.from.Address); err != nil {
		return err
	}
	for _, to := range e.to {
		if err := c.Rcpt(to.Address); err != nil {
			return fmt.Errorf("%s: %w", to.Address, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func helloName() string {
	// The server judges the greeting, not us, and a hostname that doesn't resolve is still
	// better than the library's "localhost".
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "localhost"
}

// chooseAuth picks PLAIN or LOGIN, whichever the server offers, preferring PLAIN.
//
// Neither is net/smtp's PlainAuth, which won't send a password over a connection that isn't
// encrypted unless the server is localhost. A relay on a home network that takes a password
// but has no certificate is an ordinary setup, and whether to trust the network is the user's
// call, made by configuring it.
func chooseAuth(offered, username, password string) (smtp.Auth, error) {
	mechs := strings.Fields(strings.ToUpper(offered))
	switch {
	case slices.Contains(mechs, "PLAIN"):
		return plainAuth{username, password}, nil
	case slices.Contains(mechs, "LOGIN"):
		return &loginAuth{username: username, password: password}, nil
	case len(mechs) == 0:
		return nil, errors.New("the server doesn't offer to authenticate, but a username is set")
	default:
		return nil, fmt.Errorf("the server offers authentication by %s, and only PLAIN and LOGIN are supported", offered)
	}
}

type plainAuth struct{ username, password string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected challenge during PLAIN authentication")
	}
	return nil, nil
}

// loginAuth answers the server's prompts in turn, username then password. The prompts' wording
// varies between servers, so it's their order that counts.
type loginAuth struct {
	username, password string
	step               int
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.username), nil
	case 2:
		return []byte(a.password), nil
	}
	return nil, errors.New("unexpected challenge during LOGIN authentication")
}
