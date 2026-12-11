package main

// Terminal screen: logo, URL prompt, spinner and status panel.

import (
	"bufio"
	"fmt"
	"net"
	neturl "net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

var version = "1.0.0"

var clickKey = map[bool]string{true: "⌘", false: "Ctrl"}[runtime.GOOS == "darwin"]

var logo = []string{
	`██████╗  ██████╗ ██████╗ ███████╗███████╗██╗  ██╗`,
	`██╔══██╗██╔════╝ ██╔══██╗██╔════╝██╔════╝██║ ██╔╝`,
	`██████╔╝██║  ███╗██████╔╝█████╗  █████╗  █████╔╝ `,
	`██╔═══╝ ██║   ██║██╔═══╝ ██╔══╝  ██╔══╝  ██╔═██╗ `,
	`██║     ╚██████╔╝██║     ███████╗███████╗██║  ██╗`,
	`╚═╝      ╚═════╝ ╚═╝     ╚══════╝╚══════╝╚═╝  ╚═╝`,
}

// 256-colour gradient, which every macOS and Linux terminal can show.
var gradient = []int{51, 45, 39, 33, 69, 105}

var (
	isTerm = term.IsTerminal(int(os.Stdout.Fd()))
	colour = isTerm && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
)

func paint(code, s string) string {
	if !colour {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func bold(s string) string   { return paint("1", s) }
func dim(s string) string    { return paint("2", s) }
func cyan(s string) string   { return paint("38;5;45", s) }
func green(s string) string  { return paint("38;5;78", s) }
func yellow(s string) string { return paint("38;5;221", s) }
func red(s string) string    { return paint("38;5;203", s) }

func banner() {
	if !isTerm {
		return
	}
	width, _, err := term.GetSize(int(os.Stdout.Fd()))
	fmt.Println()
	if err == nil && width > 0 && width < 54 {
		fmt.Println("  " + bold(cyan("pgpeek")))
	} else {
		for i, line := range logo {
			fmt.Println("  " + paint(fmt.Sprintf("38;5;%d", gradient[i]), line))
		}
	}
	fmt.Printf("\n  %s %s\n\n", bold("PostgreSQL & Neon, in your browser"), dim("v"+version))
}

// askURL reads the database URL without echoing it, so the password stays off
// the screen and out of the shell history.
func askURL() (string, error) {
	fd := int(os.Stdin.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	defer func() { signal.Stop(interrupted); close(done) }()
	go func() {
		select {
		case <-interrupted:
			term.Restore(fd, state)
			fmt.Println()
			os.Exit(130)
		case <-done:
		}
	}()

	fmt.Println("  Paste your database URL and press Enter " + dim("(input is hidden)"))
	fmt.Print("  " + cyan("❯ "))
	raw, err := term.ReadPassword(fd)
	// Tolerate a quoted URL, or a whole `psql '...'` command as Neon shows it.
	url := strings.TrimSpace(string(raw))
	url = strings.Trim(strings.TrimPrefix(url, "psql "), `'"`)
	if url == "" {
		fmt.Println()
	} else {
		fmt.Println(dim("received " + redact(url)))
	}
	fmt.Println()
	return url, err
}

// redact keeps only what is safe to show from a connection URL.
func redact(url string) string {
	u, err := neturl.Parse(url)
	if err != nil || u.Host == "" {
		return "connection string"
	}
	host, _, err := net.SplitHostPort(u.Host)
	if err != nil {
		host = u.Host
	}
	return host + u.Path
}

// spin animates a label until the returned function is called.
func spin(label string) (stop func()) {
	if !colour {
		return func() {}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		tick := time.NewTicker(80 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			fmt.Printf("\r  %s %s", cyan(string(frames[i%len(frames)])), dim(label))
			select {
			case <-quit:
				fmt.Print("\r\x1b[K")
				return
			case <-tick.C:
			}
		}
	}()
	return func() { close(quit); <-done }
}

type session struct {
	url, database, host, user, version string
	tables                             int
	write                              bool
	took                               time.Duration
}

func panel(s session) {
	mode := green("read-only")
	if s.write {
		mode = yellow("editing enabled") + dim("  (--read-only to block changes)")
	}
	row := func(k, v string) { fmt.Printf("  %s  %s %s\n", cyan("│"), dim(fmt.Sprintf("%-9s", k)), v) }
	fmt.Printf("  %s %s\n", green("●"), bold("Connected")+dim(fmt.Sprintf(" in %d ms", s.took.Milliseconds())))
	fmt.Println("  " + cyan("│"))
	row("database", s.database)
	row("server", "PostgreSQL "+s.version+" @ "+s.host)
	row("user", s.user)
	row("tables", fmt.Sprint(s.tables))
	row("mode", mode)
	fmt.Println("  " + cyan("│"))
	row("open", link(s.url, bold(cyan(s.url)))+dim("  ("+clickKey+"+click)"))
	fmt.Println()
}

// link marks text as a hyperlink (OSC 8); other terminals just show the text.
func link(url, text string) string {
	if !colour {
		return text
	}
	return "\x1b]8;;" + url + "\x1b\\" + text + "\x1b]8;;\x1b\\"
}

// commands handles the keys typed while the server runs.
func commands(url string, quit func()) {
	if !isTerm || !term.IsTerminal(int(os.Stdin.Fd())) {
		return
	}
	fmt.Printf("  %s open browser   %s quit %s\n\n", bold("o ⏎"), bold("q ⏎"), dim("(or Ctrl+C)"))
	go func() {
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			switch strings.ToLower(strings.TrimSpace(in.Text())) {
			case "o":
				openBrowser(url)
			case "q":
				quit()
				return
			}
		}
	}()
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "  %s %s\n    %v\n\n", red("✗"), bold(what), err)
	os.Exit(1)
}
