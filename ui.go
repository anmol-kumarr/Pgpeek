package main

// Terminal screen: logo, spinner and status panel.

import (
	"bufio"
	"fmt"
	"net"
	neturl "net/url"
	"os"
	"runtime"
	"strings"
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
	fmt.Printf("\n  %s %s\n\n", bold("Your databases, in your browser"), dim("v"+version))
}

// redact keeps only what is safe to show from a connection URL.
func redact(url string) string {
	if path, ok := sqlitePath(url); ok {
		return path
	}
	u, err := neturl.Parse(url)
	// With an unescaped @, ? or # in the password, part of it would pass for the host.
	if n := strings.Count(url, "@"); n > 1 || n == 1 && err == nil && u.User == nil || n == 1 && strings.ContainsAny(url[:strings.Index(url, "@")], "?#") {
		return "connection string"
	}
	if err != nil {
		if m := multiHost.FindStringSubmatch(url); m != nil {
			return m[3] + m[4]
		}
	}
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

func panel(s *Info, url string, write bool, took time.Duration) {
	mode := green("read-only")
	if write {
		mode = yellow("editing enabled") + dim("  (--read-only to block changes)")
	}
	row := func(k, v string) { fmt.Printf("  %s  %s %s\n", cyan("│"), dim(fmt.Sprintf("%-11s", k)), v) }
	fmt.Printf("  %s %s\n", green("●"), bold("Connected")+dim(fmt.Sprintf(" in %d ms", took.Milliseconds())))
	fmt.Println("  " + cyan("│"))
	row("database", s.Current)
	row("server", s.Product+" "+s.Version+" @ "+s.Host)
	if s.User != "" {
		row("user", s.User)
	}
	row(s.Counted, fmt.Sprint(s.Tables))
	row("mode", mode)
	fmt.Println("  " + cyan("│"))
	row("open", link(url, bold(cyan(url)))+dim("  ("+clickKey+"+click)"))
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

func failed(what string, err error) {
	fmt.Fprintf(os.Stderr, "  %s %s\n    %v\n\n", red("✗"), bold(what), err)
}

func fatal(what string, err error) {
	failed(what, err)
	os.Exit(1)
}
