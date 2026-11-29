// Command frontdoor is the single HTTP origin for a ggtabs cluster.
//
// tabc serves its page on loopback with an ephemeral port, and a Cloudflare
// quick tunnel can only be pointed at one upstream, so the pod runs this in
// the same network namespace and it fans requests out:
//
//	/t/...   -> the tabc page (and its WebSockets), read from tabc's state file
//	/tabc    -> redirect to the current page
//	anything -> the Inference Gateway (llama-server, including its Web UI)
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// record is the part of tabc's state.json this needs.
type record struct {
	URL    string `json:"url"`
	Status string `json:"status"`
}

func main() {
	listen := flag.String("listen", ":8080", "address to serve on")
	gateway := flag.String("gateway", "http://127.0.0.1:8080", "Inference Gateway base URL")
	stateDir := flag.String("state-dir", "/var/lib/tabc-node/run/tabc", "directory holding tabc containers' state.json")
	flag.Parse()

	gatewayURL, err := url.Parse(*gateway)
	if err != nil {
		log.Fatalf("gateway %q: %v", *gateway, err)
	}

	pages := &pageProxy{stateDir: *stateDir}

	mux := http.NewServeMux()
	mux.HandleFunc("/t/", pages.serve)
	mux.HandleFunc("/t", pages.redirect)
	mux.HandleFunc("/tabc", pages.redirect)
	mux.Handle("/", httputil.NewSingleHostReverseProxy(gatewayURL))

	log.Printf("frontdoor on %s: /t/ -> tabc page, / -> %s", *listen, gatewayURL)
	srv := &http.Server{Addr: *listen, Handler: logRequests(mux)}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// pageProxy forwards to the tabc page whose address it finds in tabc's state
// directory. tabc picks an ephemeral loopback port at start, so the address is
// looked up rather than configured.
type pageProxy struct {
	stateDir string

	mu      sync.Mutex
	origin  string
	at      time.Time
	proxied string
	proxy   *httputil.ReverseProxy
}

// target returns the newest running container's page URL.
func (p *pageProxy) target() (*url.URL, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if time.Since(p.at) < time.Second && p.origin != "" {
		return url.Parse(p.origin)
	}
	p.origin, p.at = "", time.Time{}

	paths, _ := filepath.Glob(filepath.Join(p.stateDir, "*", "state.json"))
	sort.Strings(paths)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec record
		if err := json.Unmarshal(data, &rec); err != nil {
			continue
		}
		if rec.URL == "" || rec.Status == "stopped" {
			continue
		}
		parsed, err := url.Parse(rec.URL)
		if err != nil {
			continue
		}
		p.origin = parsed.String()
		return parsed, nil
	}
	return nil, fmt.Errorf("no running tabc container in %s", p.stateDir)
}

// redirect sends /tabc to the current page, so the token need not be known.
func (p *pageProxy) redirect(w http.ResponseWriter, r *http.Request) {
	target, err := p.target()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	http.Redirect(w, r, target.Path, http.StatusFound)
}

// serve proxies to the page. Paths are forwarded unchanged: the page resolves
// its assets and WebSockets relative to /t/<token>/, so only the address of
// the tabc process is rewritten.
func (p *pageProxy) serve(w http.ResponseWriter, r *http.Request) {
	target, err := p.target()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	// One proxy per origin: tabc's port changes when its container restarts.
	p.mu.Lock()
	if p.proxy == nil || p.proxied != target.String() {
		p.proxy = newPageProxy(target)
		p.proxied = target.String()
	}
	proxy := p.proxy
	p.mu.Unlock()

	r.Header.Set("X-Forwarded-Host", r.Host)
	r.Header.Set("X-Forwarded-Proto", scheme(r))
	proxy.ServeHTTP(w, r)
}

// newPageProxy forwards to one tabc page, keeping the request's path.
func newPageProxy(origin *url.URL) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = origin.Scheme
			pr.Out.URL.Host = origin.Host
			// The Host header stays the caller's: tabc checks a WebSocket's
			// Origin against it, and rewriting it to 127.0.0.1:<port> makes
			// the page's own connection look like a cross-origin request.
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("page proxy: %v", err)
			http.Error(w, err.Error(), http.StatusBadGateway)
		},
	}
}

func scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		return proto
	}
	return "http"
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/t/") || !strings.HasPrefix(r.URL.Path, "/health") {
			log.Printf("%s %s %s (%s)", r.Method, r.URL.Path, r.Host, time.Since(start).Round(time.Millisecond))
		}
	})
}
