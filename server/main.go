// Command familysync is a small self-hosted sync server for the Mahood family app.
// It replaces the shared Google Drive folder as the "mailbox" phones swap
// encrypted change files through, and tells phones the moment something new
// arrives. It never has the family key, so it cannot read anything it stores.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

var version = "dev" // set at build time with -ldflags "-X main.version=..."

const usage = `familysync - self-hosted sync server for the Mahood family app

Usage:
  familysync serve                     run the server (the default)
  familysync add-family <name>         create a family and print its token
  familysync families                  list families and how much they store
  familysync reset-token <name>        give a family a new token (old one stops working)
  familysync remove-family <name>      delete a family and all of its files
  familysync check <url> <token>       test a running server end to end
  familysync version

Settings (flags for serve, or environment variables):
  -data      FAMILYSYNC_DATA        where files are kept     (default /var/lib/familysync)
  -addr      FAMILYSYNC_ADDR        address to listen on     (default :8080)
  -domain    FAMILYSYNC_DOMAIN      public domain name; turns on automatic HTTPS
                                    from Let's Encrypt on ports 443 and 80
  -email     FAMILYSYNC_EMAIL       optional contact email for Let's Encrypt
  -max-upload-mb  FAMILYSYNC_MAX_UPLOAD_MB  largest single file   (default 16)
  -quota-mb       FAMILYSYNC_QUOTA_MB       most a family can store, 0 = no limit (default 2048)
  -log-requests   FAMILYSYNC_LOG_REQUESTS   log every request (default false)

The admin commands (add-family etc.) only need -data / FAMILYSYNC_DATA.
`

func main() {
	log.SetFlags(log.LstdFlags)
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "add-family", "families", "list-families", "reset-token", "remove-family":
		err = admin(cmd, args)
	case "check":
		err = check(args)
	case "check-health": // used by the Docker HEALTHCHECK
		err = checkHealth()
	case "version", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

func envBool(name string) bool {
	b, _ := strconv.ParseBool(os.Getenv(name))
	return b
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	dataDir := fs.String("data", env("FAMILYSYNC_DATA", "/var/lib/familysync"), "")
	addr := fs.String("addr", env("FAMILYSYNC_ADDR", ":8080"), "")
	domain := fs.String("domain", env("FAMILYSYNC_DOMAIN", ""), "")
	email := fs.String("email", env("FAMILYSYNC_EMAIL", ""), "")
	maxMB := fs.Int("max-upload-mb", envInt("FAMILYSYNC_MAX_UPLOAD_MB", 16), "")
	quotaMB := fs.Int("quota-mb", envInt("FAMILYSYNC_QUOTA_MB", 2048), "")
	logReq := fs.Bool("log-requests", envBool("FAMILYSYNC_LOG_REQUESTS"), "")
	fs.Parse(args)

	store, err := OpenStore(*dataDir)
	if err != nil {
		return fmt.Errorf("opening data directory: %w", err)
	}
	fams, _ := store.Families()
	srv := &Server{
		store:       store,
		maxUpload:   int64(*maxMB) << 20,
		quota:       int64(*quotaMB) << 20,
		heartbeat:   25 * time.Second,
		version:     version,
		logRequests: *logReq,
	}
	log.Printf("familysync %s: data in %s, %d %s", version, *dataDir, len(fams), plural(len(fams), "family", "families"))
	if len(fams) == 0 {
		log.Printf("no families yet: run 'familysync add-family <name>' to create one")
	}

	handler := srv.Handler()
	servers := []*http.Server{}
	if *domain != "" {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(*domain),
			Cache:      autocert.DirCache(*dataDir + "/certs"),
			Email:      *email,
		}
		https := newHTTPServer(":443", handler)
		https.TLSConfig = &tls.Config{GetCertificate: m.GetCertificate, NextProtos: []string{"h2", "http/1.1", "acme-tls/1"}, MinVersion: tls.VersionTLS12}
		http80 := newHTTPServer(":80", m.HTTPHandler(nil))
		servers = append(servers, https, http80)
		go func() {
			log.Printf("HTTP on :80 (certificate checks and redirect to HTTPS)")
			logServe(http80.ListenAndServe())
		}()
		go func() {
			log.Printf("HTTPS for %s on :443 (certificate from Let's Encrypt)", *domain)
			logServe(https.ListenAndServeTLS("", ""))
		}()
		// Plain HTTP on -addr too, for use on the home network or behind a proxy, unless it clashes.
		if *addr != "" && *addr != ":80" && *addr != ":443" {
			plain := newHTTPServer(*addr, handler)
			servers = append(servers, plain)
			go func() { log.Printf("plain HTTP on %s", *addr); logServe(plain.ListenAndServe()) }()
		}
	} else {
		plain := newHTTPServer(*addr, handler)
		servers = append(servers, plain)
		go func() {
			log.Printf("listening on %s (plain HTTP; set FAMILYSYNC_DOMAIN for HTTPS)", *addr)
			logServe(plain.ListenAndServe())
		}()
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Printf("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		s.Shutdown(ctx)
	}
	return nil
}

func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute, // the events stream lifts this for itself
		IdleTimeout:       2 * time.Minute,
	}
}

func logServe(err error) {
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server stopped: %v", err)
	}
}

func checkHealth() error {
	addr := env("FAMILYSYNC_ADDR", ":8080")
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	c := &http.Client{Timeout: 4 * time.Second}
	res, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("healthz: %s", res.Status)
	}
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func admin(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	dataDir := fs.String("data", env("FAMILYSYNC_DATA", "/var/lib/familysync"), "data directory")
	fs.Parse(args)
	name := strings.Join(fs.Args(), " ")
	store, err := OpenStore(*dataDir)
	if err != nil {
		return err
	}
	switch cmd {
	case "add-family":
		if name == "" {
			return errors.New("usage: familysync add-family <name>")
		}
		_, token, err := store.AddFamily(name)
		if err != nil {
			return err
		}
		fmt.Printf("Created family %q.\n\nFamily token (keep it private, it is only shown now):\n\n  %s\n\n", name, token)
		fmt.Println("Test the server with:  familysync check <server address> <token>")
	case "families", "list-families":
		list, err := store.Families()
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("No families yet. Create one with: familysync add-family <name>")
		}
		for _, f := range list {
			n, b := store.Usage(f.ID)
			fmt.Printf("%-24s %6d files  %8s  created %s\n", f.Name, n, humanBytes(b), time.Unix(f.Created, 0).Format("2006-01-02"))
		}
	case "reset-token":
		token, err := store.ResetToken(name)
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("no family called %q", name)
		}
		if err != nil {
			return err
		}
		fmt.Printf("New token for %q (the old one no longer works):\n\n  %s\n", name, token)
	case "remove-family":
		if err := store.RemoveFamily(name); errors.Is(err, ErrNotFound) {
			return fmt.Errorf("no family called %q", name)
		} else if err != nil {
			return err
		}
		fmt.Printf("Removed family %q and all of its files.\n", name)
	}
	return nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
