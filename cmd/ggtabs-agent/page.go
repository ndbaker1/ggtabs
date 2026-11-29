package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// The node's page: the tab that is a node, showing one frame for each
// container the node runs, and saying it is still here.
const (
	pingInterval  = 5 * time.Second
	pageTimeoutWS = 25 * time.Second
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1 << 10,
	WriteBufferSize: 1 << 10,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

// page is one tab, joined: the WebSocket the tab holds, the node it
// belongs to, and the containers it shows.
type page struct {
	agent *agent
	node  string

	mu   sync.Mutex
	conn *websocket.Conn

	closeOnce sync.Once
	closed    chan struct{}
}

// notifyPage tells a node's page what its node now runs, if it is open.
func (a *agent) notifyPage(node string) {
	p := a.nodeFor(node)
	if p == nil {
		return
	}
	go p.sendContainers()
}

// close ends the page, which ends the node.
func (p *page) close() {
	p.closeOnce.Do(func() {
		close(p.closed)
		p.mu.Lock()
		if p.conn != nil {
			_ = p.conn.Close()
		}
		p.mu.Unlock()
	})
}

// sendContainers writes the node's containers to the page.
func (p *page) sendContainers() {
	message, err := json.Marshal(map[string]any{
		"type":       "containers",
		"containers": p.agent.runningPods(p.node),
	})
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil {
		return
	}
	_ = p.conn.WriteMessage(websocket.TextMessage, message)
}

// join is where a tab becomes a node: the page opens a WebSocket, says
// what it is, and holds it open for as long as the tab is a node.
func (a *agent) join(w http.ResponseWriter, r *http.Request) {
	hello := hello{
		Platform: r.URL.Query().Get("platform"),
		Browser:  r.URL.Query().Get("browser"),
		Model:    r.URL.Query().Get("model"),
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	name := nodeName(hello, suffix())
	p := &page{agent: a, node: name, conn: conn, closed: make(chan struct{})}

	a.mu.Lock()
	if a.shutdown {
		a.mu.Unlock()
		conn.Close()
		return
	}
	a.pages[name] = p
	a.mu.Unlock()

	if err := a.registerNode(r.Context(), name, hello); err != nil {
		a.log.Printf("node %s: %v", name, err)
		a.mu.Lock()
		delete(a.pages, name)
		a.mu.Unlock()
		conn.Close()
		return
	}
	a.log.Printf("node %s joined (%s)", name, hello.describe())

	// A tab that stops answering is a tab that was closed, or whose
	// device slept: the node goes, and its pods with it. Any frame counts
	// as an answer, because a proxy may swallow the pongs - Cloudflare, for
	// one, answers a WebSocket ping itself and never forwards it.
	conn.SetReadDeadline(time.Now().Add(pageTimeoutWS))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pageTimeoutWS))
	})

	writing := make(chan struct{})
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		defer close(writing)
		for {
			select {
			case <-p.closed:
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(pingInterval)); err != nil {
					p.close()
					return
				}
				if err := a.renewLease(r.Context(), name); err != nil {
					a.log.Printf("lease of %s: %v", name, err)
				}
				p.sendContainers()
			}
		}
	}()

	p.sendContainers()

	// The page says nothing the agent needs: its own frames talk to the
	// containers. Reading is how the tab is watched.
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				a.log.Printf("node %s: %v", name, err)
			}
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(pageTimeoutWS))
	}

	a.log.Printf("node %s left", name)
	p.close()
	<-writing
	a.mu.Lock()
	delete(a.pages, name)
	a.mu.Unlock()
	if err := a.removeNode(r.Context(), name); err != nil {
		a.log.Printf("removing node %s: %v", name, err)
	}
}

// container is the proxy from a node's page to one pod's page: the
// pod's tabc serves it on the sandbox's loopback, so the connection is
// made from inside the sandbox.
func (a *agent) container(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/c/")
	uid, tail, _ := strings.Cut(rest, "/")

	b := a.boxOf(uid)
	if b == nil || b.page == "" || b.sandbox == nil {
		http.Error(w, "no such container", http.StatusNotFound)
		return
	}

	target, err := url.Parse(b.page)
	if err != nil {
		http.Error(w, "the container's page is not an address", http.StatusInternalServerError)
		return
	}

	proxy := &httputil.ReverseProxy{
		Transport:     b.sandbox.Transport(),
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target.Host
			// The page builds its own addresses from its location, so
			// the prefix it is served under is the one tabc serves it
			// under, and nothing is rewritten inside the page.
			pr.Out.URL.Path = target.Path + tail
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			// tabc checks a WebSocket's Origin against the Host, so the
			// caller's Host is kept: the page's own connection is not
			// cross-origin.
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			a.log.Printf("container %s: %v", uid, err)
			http.Error(w, "the container's page did not answer", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// logs serves a pod's log, which is where its program's output went.
func (a *agent) logs(w http.ResponseWriter, r *http.Request) {
	namespace := r.URL.Query().Get("namespace")
	name := r.URL.Query().Get("pod")
	if namespace == "" || name == "" || strings.ContainsAny(namespace+name, "/\\") {
		http.Error(w, "namespace and pod are needed", http.StatusBadRequest)
		return
	}
	raw, err := os.ReadFile(filepath.Join(a.stateDir, "logs", namespace+"_"+name+".log"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(raw)
}

// index is the page a browser opens to become a node.
func (a *agent) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprint(w, indexPage)
}

// suffix is a short random name part, so that two tabs are two nodes.
func suffix() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	}
	return hex.EncodeToString(raw[:])
}

// indexPage is the node's page: a frame for each container the node
// runs, and the WebSocket that keeps the node alive while it is open.
const indexPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ggtabs node</title>
<style>
  :root { color-scheme: dark; }
  body { margin: 0; font: 14px/1.4 ui-monospace, SFMono-Regular, Menlo, monospace;
         background: #111; color: #ddd; height: 100vh; display: flex; flex-direction: column; }
  header { padding: 8px 12px; border-bottom: 1px solid #222; display: flex; gap: 12px; align-items: center; }
  #state { padding: 2px 8px; border-radius: 10px; background: #333; }
  #state.up { background: #1b5e20; }
  #state.down { background: #b71c1c; }
  main { flex: 1; display: flex; flex-wrap: wrap; gap: 8px; padding: 8px; overflow: auto; }
  iframe { flex: 1 1 420px; min-height: 320px; border: 1px solid #222; border-radius: 8px; background: #000; }
  .empty { color: #777; padding: 12px; }
</style>
</head>
<body>
<header>
  <strong>ggtabs</strong>
  <span id="state" class="down">connecting</span>
  <span id="node"></span>
</header>
<main id="frames"><div class="empty">waiting for a pod to be scheduled to this tab…</div></main>
<script>
const state = document.getElementById('state');
const frames = document.getElementById('frames');
const shown = new Map();

let beat = 0;

function connect() {
  const scheme = location.protocol === 'https:' ? 'wss' : 'ws';
  const query = new URLSearchParams({
    platform: navigator.platform || '',
    browser: (navigator.userAgentData && navigator.userAgentData.brands || [])
      .map(b => b.brand + ' ' + b.version).join(', ') || navigator.userAgent,
    model: navigator.userAgentData && navigator.userAgentData.platform || navigator.platform || ''
  });
  const socket = new WebSocket(scheme + '://' + location.host + '/join?' + query);
  socket.onopen = () => {
    state.textContent = 'node'; state.className = 'up';
    // The agent watches for this: a proxy in front of it may answer
    // WebSocket pings itself, so liveness is said in the page instead.
    beat = setInterval(() => {
      if (socket.readyState === 1) socket.send('{"type":"beat"}');
    }, 5000);
  };
  socket.onclose = () => {
    clearInterval(beat);
  };
  socket.onclose = () => {
    state.textContent = 'disconnected'; state.className = 'down';
    setTimeout(connect, 2000);
  };
  socket.onmessage = (event) => {
    let message;
    try { message = JSON.parse(event.data); } catch (e) { return; }
    if (message.type !== 'containers') return;
    const wanted = new Set();
    for (const container of message.containers || []) {
      wanted.add(container.id);
      const known = shown.get(container.id);
      if (known) {
        // tabc restarted the container: its page has a new address, and
        // the guest only comes back if the frame goes there.
        if (known.getAttribute('src') !== container.url) known.src = container.url;
        continue;
      }
      const frame = document.createElement('iframe');
      frame.src = container.url;
      frame.title = container.id;
      frames.appendChild(frame);
      shown.set(container.id, frame);
    }
    for (const [id, frame] of shown) {
      if (wanted.has(id)) continue;
      frame.remove();
      shown.delete(id);
    }
    const empty = frames.querySelector('.empty');
    if (empty && shown.size > 0) empty.remove();
  };
}
connect();
</script>
</body>
</html>
`
