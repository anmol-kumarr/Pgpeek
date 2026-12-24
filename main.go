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
	url := os.Getenv("DATABASE_URL")
	if len(positional) > 0 {
		url = positional[0]
	}
	if len(positional) > 1 {
		flag.Usage()
		os.Exit(2)
	}

	banner()
	asking := url == "" && isTerm && term.IsTerminal(int(os.Stdin.Fd()))
	if url == "" && !asking {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
		os.Exit(2)
	}

	write := !*readOnly

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		questions wizard
		start     time.Time
		db        Engine
		info      *Info
	)
	for {
		if asking {
			var err error
			if url, err = questions.ask(); err == io.EOF {
				os.Exit(130)
			} else if err != nil {
				fatal("Could not read the answer", err)
			}
		}
		start = time.Now()
		stopSpin := spin("Connecting to " + redact(url))
		var err error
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
		if !asking {
			fatal("Cannot connect", err)
		}
		failed("Cannot connect", err) // and ask again
	}
	defer db.Close()
	took := time.Since(start)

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
