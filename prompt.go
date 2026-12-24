package main

// Questions asked at start when no URL is given: which database, then how to
// reach it.

import (
	"errors"
	"fmt"
	"io"
	"net"
	neturl "net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"
)

type database struct {
	label, hint string
	scheme      string // empty for SQLite, which is a file
	port        string
	user        string // suggested user; empty means a login is optional
	nameLabel   string
	name        string // suggested database; empty means it is optional
	example     string
}

var databases = []database{
	{"PostgreSQL", "Neon, Supabase, RDS", "postgresql", "5432", "postgres", "Database", "postgres", "postgresql://user:password@host/dbname?sslmode=require"},
	{"MySQL", "MariaDB", "mysql", "3306", "root", "Database", "", "mysql://user:password@host:3306/dbname"},
	{"SQLite", "a file on this computer", "", "", "", "", "", ""},
	{"Redis", "Valkey", "redis", "6379", "", "Database number", "0", "redis://user:password@host:6379/0"},
	{"MongoDB", "Atlas", "mongodb", "27017", "", "Database", "", "mongodb+srv://user:password@host/dbname"},
	{"Cassandra", "ScyllaDB", "cassandra", "9042", "", "Keyspace", "", "cassandra://user:password@host:9042/keyspace"},
}

// buildURL puts the answers together, escaping special characters.
func buildURL(d database, host, port, user, password, name string, useTLS bool) string {
	u := neturl.URL{Scheme: d.scheme, Host: host, Path: "/" + name}
	if port != "" {
		if strings.Count(host, ":") > 1 && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		u.Host = host + ":" + port
	}
	switch {
	case password != "":
		u.User = neturl.UserPassword(user, password)
	case user != "":
		u.User = neturl.User(user)
	}
	q := neturl.Values{}
	if d.scheme == "mongodb" && isAtlas(host) {
		u.Scheme, u.Host = "mongodb+srv", host
	} else {
		if d.scheme == "mongodb" && user != "" {
			q.Set("authSource", "admin")
		}
		if useTLS {
			switch d.scheme {
			case "postgresql":
				q.Set("sslmode", "require")
			case "redis":
				u.Scheme = "rediss"
			default:
				q.Set("tls", "true")
			}
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Atlas clusters are found through a DNS record, without a port.
func isAtlas(host string) bool { return strings.HasSuffix(strings.ToLower(host), ".mongodb.net") }

func isLocal(host string) bool {
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// isPrivate says whether the host looks like a server on the same network.
func isPrivate(host string) bool {
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsPrivate() || ip == nil && !strings.Contains(host, ".")
}

// cleanURL tolerates a quoted URL, a whole `psql '...'` command as Neon shows
// it, and a URL without its scheme.
func cleanURL(raw, scheme string) string {
	url := strings.TrimSpace(raw)
	url = strings.Trim(strings.TrimPrefix(url, "psql "), `'" `)
	if url != "" && scheme != "" && !strings.Contains(url, "://") && !strings.Contains(url, "host=") {
		url = scheme + "://" + url
	}
	return url
}

// cleanPath accepts a path as typed, or as a terminal writes a dropped file.
func cleanPath(raw string) string {
	path := strings.Trim(strings.TrimSpace(raw), `'"`)
	full, _ := sqlitePath("sqlite:" + path)
	if _, err := os.Stat(full); err != nil {
		if plain := strings.ReplaceAll(path, `\ `, " "); plain != path {
			return cleanPath(plain)
		}
	}
	return full
}

// keyboard hands out one line at a time, so that no question swallows what was
// typed or pasted for the next one.
type keyboard struct{ pending []byte }

func (k *keyboard) fill() error {
	if len(k.pending) > 0 {
		return nil
	}
	buf := make([]byte, 4096)
	n, err := os.Stdin.Read(buf)
	k.pending = buf[:n]
	if n > 0 {
		return nil
	}
	if err == nil {
		err = io.EOF
	}
	return err
}

func (k *keyboard) Read(p []byte) (int, error) {
	if err := k.fill(); err != nil {
		return 0, err
	}
	n := len(k.pending)
	if i := strings.IndexAny(string(k.pending), "\r\n"); i >= 0 {
		n = i + 1
	}
	n = copy(p, k.pending[:n])
	last := k.pending[n-1]
	k.pending = k.pending[n:]
	if last == '\r' && len(k.pending) > 0 && k.pending[0] == '\n' {
		k.pending = k.pending[1:]
	}
	return n, nil
}

func (k *keyboard) Write(p []byte) (int, error) { return os.Stdout.Write(p) }

// key returns the next key: up, down, enter, quit, paste or a character.
func (k *keyboard) key() (string, error) {
	if err := k.fill(); err != nil {
		return "", err
	}
	b := k.pending
	if len(b) > 3 && b[0] > ' ' && strings.ContainsAny(string(b), ":/=.") {
		return "paste", nil // left in place for the next question
	}
	k.pending = b[1:]
	switch b[0] {
	case '\r', '\n':
		if b[0] == '\r' && len(b) > 1 && b[1] == '\n' {
			k.pending = b[2:]
		}
		return "enter", nil
	case 3, 4, 'q':
		return "quit", nil
	case 'k':
		return "up", nil
	case 'j':
		return "down", nil
	case 0x1b:
		if len(b) < 3 || b[1] != '[' && b[1] != 'O' {
			return "", nil
		}
		end := 2
		for end < len(b)-1 && (b[end] < 0x40 || b[end] > 0x7e) {
			end++
		}
		k.pending = b[end+1:]
		return map[byte]string{'A': "up", 'B': "down"}[b[end]], nil
	}
	return string(b[:1]), nil
}

var (
	errPasted = errors.New("pasted")
	errBack   = errors.New("back")
)

type option struct{ label, hint string }

// wizard asks the questions. Answers other than passwords are kept, and offered
// again when connecting fails.
type wizard struct {
	kb      keyboard
	answers map[string]string
	width   int
}

// ask returns a connection URL, or io.EOF if the user quits.
func (w *wizard) ask() (string, error) {
	if w.answers == nil {
		w.answers = map[string]string{}
	}
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	restore := func() {
		term.Restore(fd, state)
		if !dumb {
			fmt.Print("\x1b[?25h") // the menu hides the cursor
		}
	}
	stopped, done := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(stopped, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-stopped:
			restore()
			fmt.Println()
			os.Exit(130)
		case <-done:
		}
	}()
	defer func() { signal.Stop(stopped); close(done); restore(); fmt.Println() }()

	for {
		url, err := w.connection()
		if err != errBack {
			return url, err
		}
	}
}

func (w *wizard) connection() (string, error) {
	kinds := make([]option, len(databases))
	for i, d := range databases {
		kinds[i] = option{d.label, d.hint}
	}
	i, err := w.menu("Which database do you want to open?", "kind", kinds, 0, true)
	if err == errPasted {
		return w.pasted("", "")
	}
	if err != nil {
		return "", err
	}
	d := databases[i]
	if d.scheme == "" {
		return w.file()
	}

	i, err = w.menu("How do you want to connect?", d.label+" how", []option{
		{"Paste a connection URL", "from your provider's dashboard"},
		{"Enter the details", "host, user, password"},
		{"Back", ""},
	}, 0, true)
	switch {
	case err == errPasted || err == nil && i == 0:
		return w.pasted(d.scheme, d.example)
	case err != nil:
		return "", err
	case i == 2:
		return "", errBack
	}
	return w.details(d)
}

func (w *wizard) pasted(scheme, example string) (string, error) {
	if example != "" {
		w.say("    " + dim("like "+example))
	}
	for {
		raw, err := w.line("Connection URL", dim("(hidden)"), true, func(s string) string {
			if s = cleanURL(s, scheme); s == "" {
				return ""
			}
			return redact(s)
		})
		if url := cleanURL(raw, scheme); url != "" || err != nil {
			return url, err
		}
	}
}

func (w *wizard) file() (string, error) {
	path, err := w.text("Path of the SQLite file", "sqlite file", "", false, func(path string) string {
		st, err := os.Stat(cleanPath(path))
		switch {
		case err != nil:
			return "there is no such file"
		case !st.Mode().IsRegular():
			return "this is not a file"
		}
		return ""
	})
	return "sqlite:" + cleanPath(path), err
}

func (w *wizard) details(d database) (string, error) {
	host, err := w.text("Host", d.label+" host", "localhost", false, nil)
	if err != nil {
		return "", err
	}
	if strings.Contains(host, "://") { // the whole URL was given here
		return cleanURL(host, ""), nil
	}
	port := ""
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	if port == "" && !(d.scheme == "mongodb" && isAtlas(host)) {
		port, err = w.text("Port", d.label+" port", d.port, false, func(port string) string {
			if _, err := strconv.ParseUint(port, 10, 16); err != nil {
				return "the port must be a number up to 65535"
			}
			return ""
		})
		if err != nil {
			return "", err
		}
	}
	user, err := w.text("User", d.label+" user", d.user, d.user == "", nil)
	if err != nil {
		return "", err
	}
	password := ""
	if user != "" || d.scheme == "redis" { // Redis can have a password without a user
		password, err = w.line("Password", dim("(hidden, Enter for none)"), true, func(s string) string {
			if s == "" {
				return dim("none")
			}
			return "••••••"
		})
		if err != nil {
			return "", err
		}
	}
	name, err := w.text(d.nameLabel, d.label+" name", d.name, d.name == "", nil)
	if err != nil {
		return "", err
	}
	useTLS := false
	if !isLocal(host) && !(d.scheme == "mongodb" && isAtlas(host)) {
		at := 0
		if isPrivate(host) {
			at = 1
		}
		i, err := w.menu("Use an encrypted connection (TLS)?", d.label+" tls", []option{{"Yes", "cloud databases need it"}, {"No", ""}}, at, false)
		if err != nil {
			return "", err
		}
		useTLS = i == 0
	}
	return buildURL(d, host, port, user, password, name, useTLS), nil
}

var dumb = os.Getenv("TERM") == "dumb" // cannot move the cursor

func (w *wizard) say(s string) { fmt.Print(s + "\r\n") }

func (w *wizard) size() {
	w.width = 80
	if width, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && width > 0 {
		w.width = width
	}
}

// answered replaces the last rows with the question and its answer.
func (w *wizard) answered(rows int, question, answer string) {
	if dumb {
		return
	}
	fmt.Printf("\x1b[%dA\r\x1b[J", rows)
	if answer != "" {
		w.say("  " + green("✔") + " " + question + " " + dim("›") + " " + answer)
	}
}

// menu lets the user choose one option. key names the answer to remember.
func (w *wizard) menu(question, key string, options []option, at int, paste bool) (int, error) {
	if old, err := strconv.Atoi(w.answers[key]); err == nil {
		at = old
	}
	w.size()
	if dumb {
		return w.numbered(question, key, options, at)
	}
	fit := func(text, hint string) string {
		if hint == "" || len([]rune(text+hint)) >= w.width-8 {
			return ""
		}
		return dim(hint)
	}
	help := "arrow keys, then Enter"
	if paste {
		help = "arrow keys, or paste a URL"
	}
	w.say("  " + cyan("?") + " " + bold(question) + " " + fit(question, help))
	widest := 14
	for _, o := range options {
		widest = max(widest, len(o.label))
	}
	draw := func() {
		for i, o := range options {
			label := fmt.Sprintf("%-*s", widest, o.label)
			hint := fit(label, o.hint)
			if i == at {
				w.say("  " + cyan("❯ "+label) + " " + hint)
			} else {
				w.say("    " + label + " " + hint)
			}
		}
	}
	fmt.Print("\x1b[?25l")
	defer fmt.Print("\x1b[?25h")
	draw()
	for {
		k, err := w.kb.key()
		if err != nil {
			return 0, err
		}
		switch k {
		case "up":
			at = (at + len(options) - 1) % len(options)
		case "down":
			at = (at + 1) % len(options)
		case "quit":
			return 0, io.EOF
		case "enter":
			w.answers[key] = strconv.Itoa(at)
			w.answered(len(options)+1, question, cyan(options[at].label))
			return at, nil
		case "paste":
			if paste {
				fmt.Printf("\x1b[%dA\r\x1b[J", len(options)+1)
				return 0, errPasted
			}
			w.kb.pending = nil
		default:
			if n, err := strconv.Atoi(k); err == nil && n >= 1 && n <= len(options) {
				at = n - 1
			}
		}
		fmt.Printf("\x1b[%dA\r\x1b[J", len(options))
		draw()
	}
}

// numbered is the menu for terminals that cannot move the cursor.
func (w *wizard) numbered(question, key string, options []option, at int) (int, error) {
	w.say("  " + question)
	for i, o := range options {
		w.say(strings.TrimRight(fmt.Sprintf("  %d  %-14s %s", i+1, o.label, o.hint), " "))
	}
	for {
		s, err := w.line("Number", fmt.Sprintf("(%d)", at+1), false, nil)
		if err != nil {
			return 0, err
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if s == "" {
			n, err = at+1, nil
		}
		if err == nil && n >= 1 && n <= len(options) {
			w.answers[key] = strconv.Itoa(n - 1)
			return n - 1, nil
		}
	}
}

// text asks for a visible answer. Enter alone takes the suggestion. problem says
// what is wrong with an answer, and may be nil.
func (w *wizard) text(question, key, suggestion string, optional bool, problem func(string) string) (string, error) {
	if old := w.answers[key]; old != "" {
		suggestion = old
	}
	hint := ""
	if suggestion != "" {
		hint = dim("(" + suggestion + ")")
	} else if optional {
		hint = dim("(optional)")
	}
	value := func(s string) string {
		if s = strings.TrimSpace(s); s == "" {
			return suggestion
		}
		return s
	}
	for {
		s, err := w.line(question, hint, false, func(s string) string {
			switch {
			case value(s) == "" && optional:
				return dim("none")
			case value(s) == "":
				return ""
			case problem != nil && problem(value(s)) != "":
				return ""
			}
			return cyan(redactAnswer(value(s)))
		})
		if err != nil {
			return "", err
		}
		s = value(s)
		if s != "" && problem != nil {
			if wrong := problem(s); wrong != "" {
				w.say("  " + red("✗") + " " + question + " " + dim("›") + " " + s + "  " + red(wrong))
				continue
			}
		}
		if s != "" || optional {
			if !strings.Contains(s, "://") { // a URL may hold a password
				w.answers[key] = s
			}
			return s, nil
		}
	}
}

func redactAnswer(s string) string {
	if strings.Contains(s, "://") {
		return redact(cleanURL(s, ""))
	}
	return s
}

// line reads one line, then replaces it with the answer as show returns it. An
// empty string from show means the answer is not accepted, and only clears it.
func (w *wizard) line(question, hint string, hidden bool, show func(string) string) (string, error) {
	w.size()
	plain := "  ? " + question + " "
	prompt := "  " + cyan("?") + " " + bold(question) + " "
	if hint != "" {
		prompt += hint + " "
		plain += hint + " "
	}
	t := term.NewTerminal(&w.kb, prompt)
	t.SetSize(w.width, 24)
	read, typed := t.ReadLine, 0
	if hidden {
		read = func() (string, error) { return t.ReadPassword(prompt) }
	}
	s, err := read()
	if err != nil {
		w.say("")
		return "", err
	}
	if !hidden {
		typed = len([]rune(s))
	}
	if show != nil {
		w.answered((len([]rune(uncoloured(plain)))+typed)/w.width+1, question, show(s))
	}
	return s, nil
}

func uncoloured(s string) string {
	return strings.NewReplacer("\x1b[2m", "", "\x1b[0m", "").Replace(s)
}
