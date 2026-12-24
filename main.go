// pgpeek is a small local web UI for databases: PostgreSQL, MySQL, SQLite,
// Redis, MongoDB and Cassandra.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

//go:embed web
var webFiles embed.FS

const usage = `Usage:
  pgpeek                        asks which database to open
  pgpeek [flags] "postgresql://user:password@host/dbname?sslmode=require"
  DATABASE_URL=... pgpeek [flags]

Saved databases:
  pgpeek "postgresql://..." --save shop      opens it and saves it as shop
  pgpeek shop                                opens it again
  pgpeek list                                shows them all; choose one to open
  pgpeek --remove shop                       forgets it

Databases:
  postgresql://user:password@host/dbname     PostgreSQL, Neon
  mysql://user:password@host:3306/dbname     MySQL, MariaDB
  path/to/file.db   or   sqlite:file         SQLite
  redis://user:password@host:6379/0          Redis, Valkey (rediss:// for TLS)
  mongodb://user:password@host/dbname        MongoDB (or mongodb+srv://)
  cassandra://user:password@host/keyspace    Cassandra

Quote a URL given on the command line: the shell treats & and ? specially.

Flags:
`

func main() {
	port := flag.Int("port", 4321, "local port (the next free one is used if busy)")
	readOnly := flag.Bool("read-only", false, "block all changes (default: editing is allowed)")
	flag.Bool("write", true, "allow changes (the default)")
	noOpen := flag.Bool("no-open", false, "do not open the browser")
	timeout := flag.Duration("timeout", 30*time.Second, "statement timeout")
	save := flag.String("save", "", "save this connection under a `name`, to open it with: pgpeek name")
	remove := flag.String("remove", "", "forget the connection saved under this `name`")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Usage = func() {
		banner()
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}

	// Accept flags before and after the URL.
	var positional []string
	args := os.Args[1:]
	for {
		flag.CommandLine.Parse(args)
		args = flag.Args()
		if len(args) == 0 {
			break
		}
		positional = append(positional, args[0])
		args = args[1:]
	}

	if *showVersion {
		fmt.Println("pgpeek " + version)
		return
	}
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["remove"] {
		if err := removeSaved(*remove); err != nil {
			fatal("Cannot remove", err)
		}
		fmt.Printf("  %s Removed %s\n", green("✔"), *remove)
		return
	}
	if given["save"] {
		if err := checkName(*save); err != nil {
			fatal("Cannot save", err)
		}
	}
	url := os.Getenv("DATABASE_URL")
	if len(positional) > 0 {
		url = positional[0]
	}
	if len(positional) > 1 {
		flag.Usage()
		os.Exit(2)
	}

	interactive := isTerm && term.IsTerminal(int(os.Stdin.Fd()))
	var (
		list    []saved
		entry   saved // the saved connection being opened, if any
		picking = len(positional) > 0 && url == "list"
		named   = len(positional) > 0 && savedName.MatchString(url)
	)
	if named || given["save"] {
		var err error
		if list, err = loadSaved(); err != nil {
			fatal("Cannot read the saved databases", err)
		}
	}
	if picking {
		if len(list) == 0 {
			fmt.Println(`No saved databases yet. Save one with: pgpeek "postgresql://..." --save name`)
			return
		}
		if !interactive {
			for _, s := range list {
				fmt.Printf("%-14s  %s\n", s.Name, s.describe())
			}
			return
		}
	} else if named {
		var ok bool
		if entry, ok = findSaved(list, url); ok {
			url = entry.URL
		} else if _, file := sqlitePath(url); !file {
			fatal("Cannot open", noSaved(url))
		}
	}

	banner()
	asking := url == "" && interactive
	if url == "" && !asking {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		questions wizard
		newLogin  bool // the user typed another login after a refusal
		write     bool
		start     time.Time
		db        Engine
		info      *Info
	)
	answered := func(err error) {
		if err == io.EOF {
			os.Exit(130)
		} else if err != nil {
			fatal("Could not read the answer", err)
		}
	}
	if _, taken := findSaved(list, *save); taken && *save != entry.Name {
		if !interactive {
			fatal("Cannot save", fmt.Errorf("%s is already saved. To forget it: pgpeek --remove %s", *save, *save))
		}
		yes, err := questions.replace(*save)
		if answered(err); !yes {
			return
		}
	}
	for {
		var err error
		switch {
		case newLogin:
		case asking:
			url, err = questions.ask()
		case picking:
			entry, err = questions.pick(list)
			url = entry.URL
		}
		answered(err)
		write = !*readOnly
		if entry.ReadOnly && !given["read-only"] {
			write = false
		}
		start = time.Now()
		stopSpin := spin("Connecting to " + redact(url))
		if db, err = openEngine(ctx, url, write, *timeout); err == nil {
			if info, err = db.Info(ctx); err != nil {
				db.Close()
			}
		}
		stopSpin()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			break
		}
		refused := isAuthError(err)
		if refused {
			failed("The database refused the user or password", err)
		} else {
			failed("Cannot connect", err)
		}
		newLogin = false
		switch {
		case asking: // everything again, with the answers kept
		case refused && interactive:
			url, err = questions.login(url)
			answered(err)
			newLogin = true
		case !picking:
			os.Exit(1)
		}
	}
	defer db.Close()
	took := time.Since(start)
	switch {
	case given["save"]:
		remember(saved{*save, url, !write}, "Saved as "+*save+". Next time, run: pgpeek "+*save)
	case newLogin && entry.Name != "":
		remember(saved{entry.Name, url, entry.ReadOnly}, "Saved the new login for "+entry.Name)
	}

	ln, err := listen(*port)
	if err != nil {
		fatal("Cannot listen", err)
	}

	static, _ := fs.Sub(webFiles, "web")
	srv := &http.Server{
		Handler:           guard(newAPI(db, info, write, *timeout, static)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	addr := "http://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	panel(info, addr, write, took)
	if !*noOpen {
		openBrowser(addr)
	}
	commands(addr, stop)

	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	fmt.Println("\n  " + dim("Stopped."))
}

// remember saves a connection that works. Failing to save does not stop pgpeek.
func remember(s saved, message string) {
	if err := putSaved(s); err != nil {
		failed("Could not save "+s.Name, err)
		return
	}
	path, _ := savedPath()
	fmt.Printf("  %s %s\n    %s\n\n", green("✔"), message, dim("kept with its password, unencrypted, in "+path))
}

// listen binds to loopback only, trying a few ports after the preferred one.
func listen(port int) (ln net.Listener, err error) {
	for p := port; p < port+20; p++ {
		ln, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil || port == 0 {
			return ln, err
		}
	}
	return nil, err
}

// guard stops other websites from reaching the local server: the Host check
// defeats DNS rebinding, and the custom header cannot be sent cross-origin.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && host != "127.0.0.1" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.URL.Path == "/api/export" {
				// A plain download link cannot set headers.
				if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" && s != "none" {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
			} else if r.Header.Get("X-Pgpeek") != "1" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}
