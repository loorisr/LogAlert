package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type smtpMode string

const (
	modeInsecure smtpMode = "insecure"
	modeSTARTTLS smtpMode = "starttls"
	modeSSL      smtpMode = "ssl"
)

var defaultPort = map[smtpMode]int{modeInsecure: 25, modeSTARTTLS: 587, modeSSL: 465}

// provider holds the settings of well-known mail services, so that
// mailto://user:password@gmail.com is enough.
type provider struct {
	domain     *regexp.Regexp
	host       string
	mode       smtpMode
	shortLogin bool // log in with the user name instead of the address
}

var providers = []provider{
	{regexp.MustCompile(`^(gmail|googlemail)\.com$`), "smtp.gmail.com", modeSTARTTLS, false},
	{regexp.MustCompile(`^yandex\.(com|ru|ua|by|kz|uz|tr|fr)$`), "smtp.yandex.ru", modeSSL, true},
	{regexp.MustCompile(`^(hotmail|live)\.com(\.au)?$`), "smtp-mail.outlook.com", modeSTARTTLS, false},
	{regexp.MustCompile(`^(smtp\.)?outlook\.com(\.au)?$`), "smtp.outlook.com", modeSTARTTLS, false},
	{regexp.MustCompile(`^(smtp\.)?office365\.com$`), "smtp.office365.com", modeSTARTTLS, true},
	{regexp.MustCompile(`^yahoo\.(ca|com)$`), "smtp.mail.yahoo.com", modeSSL, false},
	{regexp.MustCompile(`^gmx\.(com|net|de|at|ch|fr)$`), "mail.gmx.com", modeSTARTTLS, false},
	{regexp.MustCompile(`^fastmail\.(com|cn|co\.uk|com\.au|de|es|fm|fr|im|in|jp|mx|net|nl|org|se|to|tw|uk|us)$`), "smtp.fastmail.com", modeSSL, false},
	{regexp.MustCompile(`^zoho(mail)?\.com$`), "smtp.zoho.com", modeSTARTTLS, false},
	{regexp.MustCompile(`^(\.?smtp\.)?sendgrid\.(com|net)$`), "smtp.sendgrid.net", modeSSL, true},
	{regexp.MustCompile(`^163\.com$`), "smtp.163.com", modeSSL, false},
	{regexp.MustCompile(`^(foxmail|qq)\.com$`), "smtp.qq.com", modeSTARTTLS, false},
	{regexp.MustCompile(`^comcast\.net$`), "smtp.comcast.net", modeSSL, false},
}

var hostname = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?\.)*[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?$`)

// email is mailto(s)://USER:PASSWORD@HOST[:PORT][/to...]?smtp=&from=&to=...
type email struct {
	host       string
	port       int
	mode       smtpMode
	user, pass string
	from       *mail.Address
	to         []*mail.Address
	cc, bcc    []*mail.Address
	reply      []*mail.Address
	headers    map[string]string
	html       *bool // nil: guess from the template
	skipVerify bool
	rootCAs    *x509.CertPool // tests only
}

func parseEmail(p parts, secure bool) (*email, error) {
	t := &email{user: p.user, pass: p.pass, headers: p.headers, port: p.port, mode: modeInsecure}
	if secure {
		t.mode = modeSTARTTLS
	}
	if v := p.query["user"]; v != "" {
		t.user = v
	}
	if v := p.query["pass"]; v != "" {
		t.pass = v
	}
	if v := p.query["port"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, errors.New("invalid port")
		}
		t.port = n
	}

	// Without a usable host, as in mailtos://_?user=me@example.com, the
	// domain of the user is used.
	domain := strings.ToLower(p.host)
	if net.ParseIP(strings.Trim(domain, "[]")) != nil {
		domain = strings.Trim(domain, "[]")
	} else if !hostname.MatchString(domain) {
		_, domain, _ = strings.Cut(strings.ToLower(t.user), "@")
	}
	smtpHost := p.query["smtp"]
	if smtpHost == "" {
		smtpHost = p.query["host"]
	}
	if domain == "" && smtpHost == "" {
		return nil, errors.New("missing mail server")
	}
	t.host = domain

	// The address of the account.
	address := t.user
	if address != "" && !strings.Contains(address, "@") {
		address += "@" + domain
	}

	explicitMode := p.query["mode"] != ""
	if explicitMode {
		t.mode = smtpMode(strings.ToLower(p.query["mode"]))
		if defaultPort[t.mode] == 0 {
			return nil, errors.New("mode must be ssl, starttls or insecure")
		}
	}
	if smtpHost != "" {
		t.host = smtpHost
	} else if t.user != "" {
		for _, pr := range providers {
			if !pr.domain.MatchString(domain) {
				continue
			}
			t.host = pr.host
			if !explicitMode {
				t.mode, explicitMode = pr.mode, true
			}
			if !pr.shortLogin {
				t.user = address
			}
			break
		}
	}
	if t.port == 465 && !explicitMode {
		t.mode = modeSSL
	}
	if t.port == 0 {
		t.port = defaultPort[t.mode]
	}

	if err := t.addresses(p, address); err != nil {
		return nil, err
	}
	switch strings.ToLower(p.query["format"]) {
	case "html":
		t.html = new(true)
	case "text", "markdown":
		t.html = new(false)
	}
	switch strings.ToLower(p.query["verify"]) {
	case "no", "false", "0", "off", "n", "f":
		t.skipVerify = true
	}
	return t, nil
}

func (t *email) addresses(p parts, address string) error {
	name := AppName
	from := p.query["from"]
	switch {
	case from == "":
		from = address
	case !strings.Contains(from, "@"): // only a display name
		name, from = from, address
	default:
		name = ""
	}
	if from == "" {
		return errors.New("missing sender, add ?from=me@example.com")
	}
	var err error
	if t.from, err = parseAddress(from); err != nil {
		return errors.New("invalid sender address")
	}
	if n := p.query["name"]; n != "" {
		t.from.Name = n
	} else if t.from.Name == "" {
		t.from.Name = name
	}

	read := func(values ...string) (out []*mail.Address, err error) {
		for _, v := range values {
			for _, a := range splitAddresses(v) {
				addr, err := parseAddress(a)
				if err != nil {
					return nil, errors.New("invalid recipient address")
				}
				out = append(out, addr)
			}
		}
		return out, nil
	}
	var errs [4]error
	t.to, errs[0] = read(append(p.path, p.query["to"])...)
	t.cc, errs[1] = read(p.query["cc"])
	t.bcc, errs[2] = read(p.query["bcc"])
	t.reply, errs[3] = read(p.query["reply"])
	if len(t.to) == 0 {
		t.to = []*mail.Address{{Address: t.from.Address}}
	}
	return errors.Join(errs[:]...)
}

// splitAddresses separates "Alice <a@x.fr>, b@x.fr c@x.fr".
func splitAddresses(s string) []string {
	var out []string
	for _, e := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' }) {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if strings.Contains(e, "<") {
			out = append(out, e)
		} else {
			out = append(out, strings.Fields(e)...)
		}
	}
	return out
}

func parseAddress(s string) (*mail.Address, error) {
	name, addr := "", s
	if i := strings.LastIndex(s, "<"); i >= 0 {
		name, addr = strings.Trim(strings.TrimSpace(s[:i]), `"`), strings.TrimSuffix(strings.TrimSpace(s[i+1:]), ">")
	}
	a, err := mail.ParseAddress(strings.TrimSpace(addr))
	if err != nil {
		return nil, err
	}
	a.Name = name
	return a, nil
}

func (t *email) warn() {
	if t.mode == modeInsecure && t.pass != "" {
		slog.Warn("mailto:// sends the mail password unencrypted, use mailtos:// if the server supports it", "server", t.host)
	}
}

// channel sends one mail per recipient, like Apprise.
func (t *email) channel(_ *Sender, msg Message) channel {
	c := channel{name: "email"}
	for _, to := range t.to {
		c.jobs = append(c.jobs, func(ctx context.Context) error {
			data, err := t.compose(to, msg)
			if err != nil {
				return permanent{err}
			}
			return t.send(ctx, t.envelope(to), data)
		})
	}
	return c
}

func (t *email) envelope(to *mail.Address) []string {
	rcpt := []string{to.Address}
	for _, a := range slices.Concat(t.cc, t.bcc) {
		if !slices.Contains(rcpt, a.Address) {
			rcpt = append(rcpt, a.Address)
		}
	}
	return rcpt
}

func addressList(l []*mail.Address) string {
	out := make([]string, len(l))
	for i, a := range l {
		out[i] = a.String()
	}
	return strings.Join(out, ", ")
}

func (t *email) compose(to *mail.Address, msg Message) ([]byte, error) {
	var b bytes.Buffer
	header := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", k, strings.NewReplacer("\r", " ", "\n", " ").Replace(v))
		}
	}
	_, domain, _ := strings.Cut(t.from.Address, "@")
	header("From", t.from.String())
	header("To", to.String())
	header("Cc", addressList(t.cc))
	header("Reply-To", addressList(t.reply))
	header("Subject", mime.QEncoding.Encode("utf-8", strings.ReplaceAll(msg.Title, "\n", " ")))
	header("Date", time.Now().Format(time.RFC1123Z))
	header("Message-ID", "<"+strings.ToLower(rand.Text())+"@"+domain+">")
	header("Auto-Submitted", "auto-generated")
	for _, k := range slices.Sorted(maps.Keys(t.headers)) {
		header(k, mime.QEncoding.Encode("utf-8", t.headers[k]))
	}
	header("MIME-Version", "1.0")

	kind := "text/plain; charset=utf-8"
	if t.html != nil && *t.html || t.html == nil && msg.HTML {
		kind = "text/html; charset=utf-8"
	}
	text := func(w interface{ Write([]byte) (int, error) }) error {
		q := quotedprintable.NewWriter(w)
		if _, err := q.Write([]byte(msg.Body + "\n")); err != nil {
			return err
		}
		return q.Close()
	}
	if msg.Attachment == nil {
		header("Content-Type", kind)
		header("Content-Transfer-Encoding", "quoted-printable")
		b.WriteString("\r\n")
		err := text(&b)
		return b.Bytes(), err
	}
	m := multipart.NewWriter(&b)
	header("Content-Type", "multipart/mixed; boundary="+m.Boundary())
	b.WriteString("\r\n")
	part, err := m.CreatePart(textproto.MIMEHeader{"Content-Type": {kind}, "Content-Transfer-Encoding": {"quoted-printable"}})
	if err == nil {
		err = text(part)
	}
	if err != nil {
		return nil, err
	}
	name := map[string]string{"filename": msg.Attachment.Name}
	part, err = m.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"text/plain; charset=utf-8"},
		"Content-Disposition":       {mime.FormatMediaType("attachment", name)},
		"Content-Transfer-Encoding": {"base64"},
	})
	if err != nil {
		return nil, err
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(msg.Attachment.Content))
	for len(encoded) > 0 {
		n := min(76, len(encoded))
		fmt.Fprintf(part, "%s\r\n", encoded[:n])
		encoded = encoded[n:]
	}
	err = m.Close()
	return b.Bytes(), err
}

func (t *email) send(ctx context.Context, rcpt []string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	host := strings.Trim(t.host, "[]")
	conf := &tls.Config{ServerName: host, InsecureSkipVerify: t.skipVerify, RootCAs: t.rootCAs}
	conn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(t.port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if t.mode == modeSSL {
		conn = tls.Client(conn, conf)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return classify(err)
	}
	defer c.Close()
	if name, err := os.Hostname(); err == nil && hostname.MatchString(name) {
		if err := c.Hello(name); err != nil {
			return classify(err)
		}
	}
	if t.mode == modeSTARTTLS {
		if err := c.StartTLS(conf); err != nil {
			return fmt.Errorf("STARTTLS: %w", classify(err))
		}
	}
	if t.user != "" && t.pass != "" {
		if err := c.Auth(&auth{user: t.user, pass: t.pass}); err != nil {
			return fmt.Errorf("login: %w", classify(err))
		}
	}
	if err := c.Mail(t.from.Address); err != nil {
		return classify(err)
	}
	for _, r := range rcpt {
		if err := c.Rcpt(r); err != nil {
			return classify(err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return classify(err)
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return classify(err)
	}
	_ = c.Quit() // the mail is accepted already
	return nil
}

// classify makes 5xx answers permanent: wrong password, unknown recipient...
func classify(err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 || errors.As(err, new(*tls.CertificateVerificationError)) {
		return permanent{err}
	}
	return err
}

// auth supports PLAIN, LOGIN and CRAM-MD5. Unlike smtp.PlainAuth it does not
// refuse mailto:// (without TLS), which some local relays need.
type auth struct {
	user, pass string
	cram       smtp.Auth
	plain      bool
}

func (a *auth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	a.plain, a.cram = false, nil
	has := func(name string) bool {
		return slices.ContainsFunc(server.Auth, func(s string) bool { return strings.EqualFold(s, name) })
	}
	switch {
	case has("CRAM-MD5") && !server.TLS:
		a.cram = smtp.CRAMMD5Auth(a.user, a.pass)
		return a.cram.Start(server)
	case has("PLAIN"):
		a.plain = true
		return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
	case has("LOGIN"):
		return "LOGIN", nil, nil
	}
	return "", nil, permanent{fmt.Errorf("the server offers no supported login method (%s)", strings.Join(server.Auth, " "))}
}

func (a *auth) Next(challenge []byte, more bool) ([]byte, error) {
	switch {
	case a.cram != nil:
		return a.cram.Next(challenge, more)
	case !more:
		return nil, nil
	case a.plain:
		return nil, errors.New("unexpected challenge")
	case strings.HasPrefix(strings.ToLower(string(challenge)), "user"):
		return []byte(a.user), nil
	default:
		return []byte(a.pass), nil
	}
}
