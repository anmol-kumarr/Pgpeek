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
)

//go:embed web
var webFiles embed.FS

const usage = `Usage:
  pgpeek [flags] "postgresql://user:password@host/dbname?sslmode=require"
  DATABASE_URL=... pgpeek [flags]

Flags:
`

func main() {
	port := flag.Int("port", 4321, "local port (the next free one is used if busy)")
	readOnly := flag.Bool("read-only", false, "block all changes (default: editing is allowed)")
	flag.Bool("write", true, "allow changes (the default)")
	noOpen := flag.Bool("no-open", false, "do not open the browser")
	timeout := flag.Duration("timeout", 30*time.Second, "statement timeout")
	flag.Usage = func() {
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

	url := os.Getenv("DATABASE_URL")
	if len(positional) > 0 {
		url = positional[0]
	}
	if url == "" || len(positional) > 1 {
		flag.Usage()
		os.Exit(2)
	}

	write := !*readOnly

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := openDB(ctx, url, *timeout)
	if err != nil {
		log.Fatalf("cannot connect: %v", err)
	}
	defer db.Close()

	ln, err := listen(*port)
	if err != nil {
		log.Fatalf("cannot listen: %v", err)
	}

	static, _ := fs.Sub(webFiles, "web")
	srv := &http.Server{
		Handler:           guard(newAPI(db, write, static)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	addr := "http://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	fmt.Printf("pgpeek  %s\nPress Ctrl+C to stop.\n", addr)
	if !*noOpen {
		openBrowser(addr)
	}

	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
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
