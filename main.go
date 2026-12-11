// pgpeek is a small local web UI for PostgreSQL (including Neon).
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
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
  pgpeek                        asks for the database URL
  pgpeek [flags] "postgresql://user:password@host/dbname?sslmode=require"
  DATABASE_URL=... pgpeek [flags]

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
	if url == "" && isTerm && term.IsTerminal(int(os.Stdin.Fd())) {
		var err error
		if url, err = askURL(); err != nil {
			fatal("Could not read the URL", err)
		}
	}
	if url == "" {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
		os.Exit(2)
	}

	write := !*readOnly

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	start := time.Now()
	stopSpin := spin("Connecting to " + redact(url))
	db, err := openDB(ctx, url, *timeout)
	var info session
	if err == nil {
		err = db.describe(ctx, &info)
	}
	stopSpin()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		fatal("Cannot connect", err)
	}
	defer db.Close()
	info.took, info.write = time.Since(start), write

	ln, err := listen(*port)
	if err != nil {
		fatal("Cannot listen", err)
	}

	static, _ := fs.Sub(webFiles, "web")
	srv := &http.Server{
		Handler:           guard(newAPI(db, write, static)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	addr := "http://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	info.url = addr
	panel(info)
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
