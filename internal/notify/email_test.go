package notify

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"
)

type received struct {
	from, login string
	to          []string
	data        string
	tls         bool
}

// mailServer is a minimal SMTP server.
type mailServer struct {
	auth    string // advertised mechanisms
	ssl     bool   // TLS from the start
	reject  string // answer to RCPT for "bad" recipients
	port    int
	roots   *x509.CertPool
	mu      sync.Mutex
	mails   []received
	conns   int
	tlsConf *tls.Config
}

func (m *mailServer) start(t *testing.T) *mailServer {
	t.Helper()
	https := httptest.NewTLSServer(nil) // only used for its certificate
	defer https.Close()
	m.tlsConf = &tls.Config{Certificates: https.TLS.Certificates}
	m.roots = x509.NewCertPool()
	m.roots.AddCert(https.Certificate())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	m.port = l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go m.serve(c)
		}
	}()
	return m
}

// reset changes the behavior and returns what happened before.
func (m *mailServer) reset(auth, reject string) (mails []received, conns int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mails, conns = m.mails, m.conns
	m.mails, m.conns, m.auth, m.reject = nil, 0, auth, reject
	return mails, conns
}

func (m *mailServer) serve(c net.Conn) {
	defer c.Close()
	m.mu.Lock()
	m.conns++
	auth, reject := m.auth, m.reject
	m.mu.Unlock()
	mail := received{tls: m.ssl}
	if m.ssl {
		c = tls.Server(c, m.tlsConf)
	}
	r := bufio.NewReader(c)
	say := func(s string) { fmt.Fprint(c, s+"\r\n") }
	ask := func(prompt string) string {
		say("334 " + base64.StdEncoding.EncodeToString([]byte(prompt)))
		line, _ := r.ReadString('\n')
		b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
		return string(b)
	}
	say("220 test")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			say("250-hello")
			if !mail.tls {
				say("250-STARTTLS")
			}
			if auth != "" {
				say("250-AUTH " + auth)
			}
			say("250 8BITMIME")
		case "STARTTLS":
			say("220 go")
			c = tls.Server(c, m.tlsConf)
			r = bufio.NewReader(c)
			mail.tls = true
		case "AUTH":
			kind, initial, _ := strings.Cut(arg, " ")
			if kind == "PLAIN" {
				b, _ := base64.StdEncoding.DecodeString(initial)
				mail.login = kind + strings.ReplaceAll(string(b), "\x00", ":")
			} else {
				mail.login = kind + ":" + ask("Username:") + ":" + ask("Password:")
			}
			if strings.HasSuffix(mail.login, "wrong") {
				say("535 bad credentials")
			} else {
				say("235 ok")
			}
		case "MAIL":
			mail.from = strings.Split(strings.Trim(strings.TrimPrefix(arg, "FROM:"), "<>"), ">")[0]
			say("250 ok")
		case "RCPT":
			to := strings.Trim(strings.TrimPrefix(arg, "TO:"), "<>")
			if reject != "" && strings.HasPrefix(to, "bad") {
				say(reject)
				continue
			}
			mail.to = append(mail.to, to)
			say("250 ok")
		case "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			mail.data = b.String()
			m.mu.Lock()
			m.mails = append(m.mails, mail)
			m.mu.Unlock()
			say("250 accepted")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (m *mailServer) send(t *testing.T, format string, msg Message) error {
	t.Helper()
	targets, err := parseApprise(fmt.Sprintf(format, m.port))
	if err != nil {
		t.Fatal(err)
	}
	e := targets[0].(*email)
	e.rootCAs = m.roots
	s := NewSender()
	s.retryDelays = []time.Duration{time.Millisecond}
	var first error
	for _, j := range e.channel(s, msg).jobs {
		if err := s.retry(t.Context(), quiet, "email", j); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func TestEmailModesAndLogin(t *testing.T) {
	for _, c := range []struct {
		name, auth, url, login string
		ssl, tls               bool
	}{
		{"starttls plain", "LOGIN PLAIN", "mailtos://bob:p%%40ss@127.0.0.1:%d?from=a@x.fr", "PLAIN:bob:p@ss", false, true},
		{"starttls login only", "LOGIN", "mailtos://bob:pw@127.0.0.1:%d?from=a@x.fr", "LOGIN:bob:pw", false, true},
		{"ssl", "PLAIN", "mailtos://bob:pw@127.0.0.1:%d?from=a@x.fr&mode=ssl", "PLAIN:bob:pw", true, true},
		{"plain text", "PLAIN", "mailto://bob:pw@127.0.0.1:%d?from=a@x.fr", "PLAIN:bob:pw", false, false},
		{"no login", "", "mailto://127.0.0.1:%d?from=a@x.fr", "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := (&mailServer{auth: c.auth, ssl: c.ssl}).start(t)
			if err := m.send(t, c.url, Message{Title: "t", Body: "b"}); err != nil {
				t.Fatal(err)
			}
			mails, _ := m.reset("", "")
			if len(mails) != 1 || mails[0].login != c.login || mails[0].tls != c.tls || mails[0].from != "a@x.fr" {
				t.Errorf("got %+v", mails)
			}
		})
	}
}

func TestEmailContent(t *testing.T) {
	m := (&mailServer{}).start(t)
	body := "première ligne\n.\n..deux\n" + strings.Repeat("long ", 100) + "\nfin = 100%"
	msg := Message{Title: "Erreur é 🚨\nX-Injected: 1", Body: body, Attachment: &Attachment{"last_2_lines_from_wéb.log", strings.Repeat("log é\n", 50)}}
	if err := m.send(t, "mailto://127.0.0.1:%d/t1@x.fr/t2@x.fr?from=Alertes+é%%20<a@x.fr>&cc=c@x.fr&bcc=b@x.fr&reply=r@x.fr&%%2BX-Tag=é", msg); err != nil {
		t.Fatal(err)
	}
	mails, _ := m.reset("", "")
	if len(mails) != 2 || strings.Join(mails[0].to, " ") != "t1@x.fr c@x.fr b@x.fr" || strings.Join(mails[1].to, " ") != "t2@x.fr c@x.fr b@x.fr" {
		t.Fatalf("got %+v", mails)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(mails[0].data))
	if err != nil {
		t.Fatal(err)
	}
	h := parsed.Header
	subject, err := new(mime.WordDecoder).DecodeHeader(h.Get("Subject"))
	if err != nil || subject != "Erreur é 🚨 X-Injected: 1" || h.Get("X-Injected") != "" {
		t.Errorf("subject %q, %v", subject, err)
	}
	from, err := h.AddressList("From")
	if err != nil || from[0].Name != "Alertes+é" || from[0].Address != "a@x.fr" {
		t.Errorf("from %v, %v", from, err)
	}
	if _, err := h.Date(); err != nil {
		t.Error(err)
	}
	if strings.Contains(mails[0].data, "b@x.fr") || h.Get("Message-ID") == "" || h.Get("Reply-To") != "<r@x.fr>" {
		t.Error("unexpected headers")
	}
	_, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	text, err := parts.NextPart() // decodes quoted-printable
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(text)
	if strings.TrimSpace(strings.ReplaceAll(string(got), "\r\n", "\n")) != body || !strings.HasPrefix(text.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("body %q", got)
	}
	file, err := parts.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(base64.NewDecoder(base64.StdEncoding, file))
	if string(got) != msg.Attachment.Content || file.FileName() != msg.Attachment.Name {
		t.Errorf("attachment %q %q", file.FileName(), got)
	}
	for _, line := range strings.Split(mails[0].data, "\r\n") {
		if len(line) > 998 {
			t.Errorf("line of %d bytes", len(line))
		}
	}
}

func TestEmailFormat(t *testing.T) {
	m := (&mailServer{}).start(t)
	for _, c := range []struct {
		option string
		html   bool
		want   string
	}{
		{"", false, "text/plain"}, {"", true, "text/html"}, {"&format=html", false, "text/html"}, {"&format=text", true, "text/plain"},
	} {
		if err := m.send(t, "mailto://127.0.0.1:%d?from=a@x.fr"+c.option, Message{Title: "t", Body: "é <b>x</b>", HTML: c.html}); err != nil {
			t.Fatal(err)
		}
		mails, _ := m.reset("", "")
		parsed, err := mail.ReadMessage(strings.NewReader(mails[0].data))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(quotedprintable.NewReader(parsed.Body))
		if !strings.HasPrefix(parsed.Header.Get("Content-Type"), c.want) || strings.TrimSpace(string(body)) != "é <b>x</b>" {
			t.Errorf("%+v: got %q %q", c, parsed.Header.Get("Content-Type"), body)
		}
	}
}

func TestEmailErrors(t *testing.T) {
	const unknown = "550 unknown user"
	m := (&mailServer{auth: "PLAIN", reject: unknown}).start(t)
	err := m.send(t, "mailto://bob:wrong@127.0.0.1:%d?from=a@x.fr", Message{})
	if _, conns := m.reset("", unknown); err == nil || conns != 1 {
		t.Errorf("wrong password must not be retried: %v, %d connections", err, conns)
	}
	// One bad recipient does not prevent the others from getting the mail.
	err = m.send(t, "mailto://127.0.0.1:%d/bad@x.fr/good@x.fr?from=a@x.fr", Message{})
	if mails, conns := m.reset("", "451 try later"); err == nil || len(mails) != 1 || conns != 2 {
		t.Errorf("error %v, %d mails, %d connections", err, len(mails), conns)
	}
	err = m.send(t, "mailto://127.0.0.1:%d/bad@x.fr?from=a@x.fr", Message{})
	if _, conns := m.reset("", ""); err == nil || conns != 2 {
		t.Errorf("temporary errors must be retried: %v, %d connections", err, conns)
	}
	if err := m.send(t, "mailto://bob:pw@127.0.0.1:%d?from=a@x.fr", Message{}); err == nil {
		t.Error("login impossible but no error")
	}
	// The certificate is checked unless verify=no.
	m.roots = x509.NewCertPool()
	if err := m.send(t, "mailtos://127.0.0.1:%d?from=a@x.fr", Message{}); err == nil {
		t.Error("unknown certificate accepted")
	}
	if err := m.send(t, "mailtos://127.0.0.1:%d?from=a@x.fr&verify=no", Message{}); err != nil {
		t.Error(err)
	}
}
