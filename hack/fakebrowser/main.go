// Command fakebrowser stands in for a tab: it opens the node's page,
// holds the WebSocket a real browser would hold, and fetches each
// container's page through the agent's proxy. It proves the node, the
// sandbox and the page proxy without a browser.
//
// A pod's program only runs once a real page opens the container, so
// this never boots a guest: it checks everything up to that point.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	address := flag.String("address", "http://localhost:8090", "the agent's page")
	hold := flag.Duration("hold", 5*time.Minute, "how long to stay a tab")
	flag.Parse()

	url := *address + "/join?platform=linux&browser=fakebrowser&model=fake-tab"
	url = "ws" + url[len("http"):]

	socket, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		log.Fatalf("joining: %v", err)
	}
	log.Printf("joined %s", *address)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	deadline := time.After(*hold)

	var mu sync.Mutex
	seen := map[string]bool{}

	// The agent watches for a frame from the tab, the way the real page
	// says it is still there.
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if err := socket.WriteMessage(websocket.TextMessage, []byte(`{"type":"beat"}`)); err != nil {
				return
			}
		}
	}()

	go func() {
		for {
			_, raw, err := socket.ReadMessage()
			if err != nil {
				log.Printf("the page ended: %v", err)
				os.Exit(1)
			}
			var message struct {
				Type       string `json:"type"`
				Containers []struct {
					ID  string `json:"id"`
					URL string `json:"url"`
				} `json:"containers"`
			}
			if json.Unmarshal(raw, &message) != nil || message.Type != "containers" {
				continue
			}
			log.Printf("the node runs %d container(s)", len(message.Containers))
			for _, container := range message.Containers {
				mu.Lock()
				known := seen[container.ID]
				seen[container.ID] = true
				mu.Unlock()
				if known {
					continue
				}
				go fetch(*address+container.URL, container.ID)
			}
		}
	}()

	select {
	case <-stop:
	case <-deadline:
	}
	_ = socket.Close()
}

// fetch asks a container's page for its HTML, through the agent, which
// makes the connection from inside the pod's network namespace.
func fetch(url, id string) {
	client := &http.Client{Timeout: 20 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		log.Printf("container %s: %v", id, err)
		return
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	log.Printf("container %s: %s, %d bytes from tabc's page", id, response.Status, len(body))
}
