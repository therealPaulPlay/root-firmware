package relaycomm

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	rootproto "github.com/rootprivacy/root-e2ee-protocol/go-server"
	"golang.org/x/sys/unix"

	"root-firmware/pkg/config"
	"root-firmware/pkg/devices"
	"root-firmware/pkg/notifications"
	"root-firmware/pkg/updater"
)

const (
	maxReconnectDelay = 10 * time.Second
	dialTimeout       = 8 * time.Second
)

type queuedMessage struct {
	bytes    []byte
	queuedAt time.Time
}

type RelayComm struct {
	server               *rootproto.Server
	highPrioSendChan     chan queuedMessage
	lowPrioSendChan      chan queuedMessage
	stopChan             chan struct{}
	doneChan             chan struct{}
	dynamicStreamQuality dynamicStreamQuality
}

var instance *RelayComm
var once sync.Once

func Init() error {
	var err error
	once.Do(func() {
		instance = &RelayComm{}
		// Product ID from config becomes the server's selfID on the wire
		productID, _ := config.Get().GetKey("id")
		productIDStr, _ := productID.(string)
		instance.server, err = rootproto.NewServer(productIDStr, rootproto.KeyStore{
			GetPrivateKey: func(keyType string) *rootproto.PrivateKey {
				switch keyType {
				case rootproto.KeyTypeP256:
					key, err := config.Get().GetProductPrivateKeyP256()
					if err != nil {
						return nil
					}
					return &rootproto.PrivateKey{Key: key, KeyType: rootproto.KeyTypeP256}
				default:
					return nil
				}
			},
			GetClientPublicKey: func(clientID string) *rootproto.PublicKey {
				device, ok := devices.Get().GetByID(clientID)
				if !ok {
					return nil
				}
				return &rootproto.PublicKey{Key: device.PublicKey, KeyType: device.PublicKeyType}
			},
			CommitClientPublicKey: func(clientID string, newPublicKey *rootproto.PublicKey) error {
				return devices.Get().RenewKey(clientID, newPublicKey.Key, newPublicKey.KeyType)
			},
		}, persistentReplayStore())
		if err != nil {
			return
		}
		registerHandlers(instance.server)
	})
	return err
}

func Get() *RelayComm {
	if instance == nil {
		panic("relaycomm not initialized - call Init() first")
	}
	return instance
}

// ClearClient drops all per-client state (cached session and replay history)
func (r *RelayComm) ClearClient(clientID string) error {
	return r.server.ClearClient(clientID)
}

func (r *RelayComm) enqueueHighPrio(bytes []byte) error {
	if r.highPrioSendChan == nil {
		return fmt.Errorf("not connected")
	}
	select {
	case r.highPrioSendChan <- queuedMessage{bytes: bytes, queuedAt: time.Now()}:
		return nil
	default:
		return fmt.Errorf("high priority send queue full")
	}
}

func (r *RelayComm) enqueueLowPrio(bytes []byte) error {
	if r.lowPrioSendChan == nil {
		return fmt.Errorf("not connected")
	}
	select {
	case r.lowPrioSendChan <- queuedMessage{bytes: bytes, queuedAt: time.Now()}:
		return nil
	default:
		return fmt.Errorf("low priority send queue full")
	}
}

// Start connects to relay server. If already running, restarts with current config
func (r *RelayComm) Start() {
	r.Stop()

	relayDomain, ok := config.Get().GetKey("relayDomain")
	if !ok {
		log.Println("RelayComm: Not starting, relay domain not configured")
		return
	}
	relayDomainStr, ok := relayDomain.(string)
	if !ok {
		log.Println("RelayComm: Not starting, relay domain has invalid type")
		return
	}
	if _, ok := config.Get().GetKey("relayKey"); !ok {
		log.Println("RelayComm: Not starting, relay key not configured")
		return
	}

	r.highPrioSendChan = make(chan queuedMessage, 25) // Keep buffer low, don't overwhelm WS
	r.lowPrioSendChan = make(chan queuedMessage, 25)
	r.stopChan = make(chan struct{})
	r.doneChan = make(chan struct{})

	go r.run(relayDomainStr)
}

// Stop shuts down the relay connection and waits for cleanup
func (r *RelayComm) Stop() {
	if r.stopChan == nil {
		return
	}
	close(r.stopChan)
	<-r.doneChan
	r.stopChan = nil
	r.doneChan = nil
	r.highPrioSendChan = nil
	r.lowPrioSendChan = nil
}

func (r *RelayComm) run(relayDomain string) {
	defer close(r.doneChan)

	delay := time.Second
	for {
		select {
		case <-r.stopChan:
			return
		default:
		}

		conn := r.dial(relayDomain)
		if conn == nil {
			select {
			case <-r.stopChan:
				return
			case <-time.After(delay):
				delay = min(delay*3/2, maxReconnectDelay)
				continue
			}
		}

		delay = time.Second
		// Drain pending writes to avoid sending old bytes (potentially with old keys) on the new connection
		for len(r.highPrioSendChan) > 0 {
			<-r.highPrioSendChan
		}
		for len(r.lowPrioSendChan) > 0 {
			<-r.lowPrioSendChan
		}
		r.dynamicStreamQuality.resetBacklog()
		if updater.MarkRelayConnected() {
			go updater.Get().CheckForUpdates()
		}
		markInitialRelayConnect()
		notifications.Get().SendPending() // Deliver notifications that failed while offline (no-op if none did)
		r.handleConnection(conn)
		conn.Close()

		select {
		case <-r.stopChan:
			return
		case <-time.After(time.Second):
		}
	}
}

// relayURL returns the relay URL which contains the client ID and relay key
func relayURL(relayDomain string) (string, bool) {
	id, hasID := config.Get().GetKey("id")
	key, hasKey := config.Get().GetKey("relayKey")
	if !hasID || !hasKey {
		return "", false
	}

	query := url.Values{}
	query.Set("client-id", fmt.Sprint(id))
	query.Set("key", fmt.Sprint(key))
	return fmt.Sprintf("wss://%s/ws?%s", relayDomain, query.Encode()), true
}

func (r *RelayComm) dial(relayDomain string) *websocket.Conn {
	wsURL, ok := relayURL(relayDomain)
	if !ok {
		return nil
	}

	dialer := websocket.Dialer{
		NetDial:          dialRelay,
		HandshakeTimeout: dialTimeout,
	}

	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		if resp != nil {
			log.Printf("RelayComm: Dial failed: %v (relay responded with %s)", err, resp.Status)
		} else {
			log.Printf("RelayComm: Dial failed: %v", err)
		}
		return nil
	}
	return conn
}

func (r *RelayComm) handleConnection(conn *websocket.Conn) {
	readDone := make(chan struct{})

	// Reader goroutine
	go func() {
		defer close(readDone)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := r.server.Receive(data, r.enqueueHighPrio); err != nil {
				log.Printf("RelayComm: Receive failed: %v", err)
			}
		}
	}()

	// Write helper — on failure, close conn and wait for reader to exit
	write := func(message queuedMessage) bool {
		if r.writeBytes(conn, message.bytes) != nil {
			conn.Close()
			<-readDone
			return false
		}
		return true
	}

	// Close socket on stop
	go func(stopChan chan struct{}) {
		select {
		case <-stopChan:
			conn.Close()
		case <-readDone:
		}
	}(r.stopChan)

	// Main socket write loop
	for {
		select {
		case <-readDone:
			return
		case message := <-r.highPrioSendChan:
			if !write(message) {
				return
			}
		case message := <-r.lowPrioSendChan:
			// Drain any pending high-priority message first
			select {
			case hi := <-r.highPrioSendChan:
				if !write(hi) {
					return
				}
			default:
			}
			r.dynamicStreamQuality.trackLowPrioQueueWrite(message, len(r.lowPrioSendChan) == 0, time.Now())
			if !write(message) {
				return
			}
		}
	}
}

func dialRelay(network, addr string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: dialTimeout, Control: func(_, _ string, conn syscall.RawConn) error {
		var err error
		controlErr := conn.Control(func(fd uintptr) {
			// Decrease unsent buffer size (by default only capped by the 4MiB send buffer) to make congestion visible faster
			if err = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, 16*1024); err != nil { // https://blog.cloudflare.com/http-2-prioritization-with-nginx/
				return
			}
			// Close connection when sent data stays unacknowledged for 30s (twice the relay's heartbeat of 15s)
			if err = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, 0x12, 30_000); err != nil {
				err = fmt.Errorf("failed to set TCP_USER_TIMEOUT (Linux only, doesn't work on other OSes): %w", err)
			}
		})
		return errors.Join(controlErr, err)
	}}
	return dialer.Dial(network, addr)
}

// markInitialRelayConnect persists that the relay has been reached at least once
func markInitialRelayConnect() {
	if val, ok := config.Get().GetKey("initialRelayConnect"); ok {
		if b, ok := val.(bool); ok && b {
			return
		}
	}
	log.Println("RelayComm: Marked initial relay connection as established")
	config.Get().SetKey("initialRelayConnect", true)
}

func (r *RelayComm) writeBytes(conn *websocket.Conn, data []byte) error {
	if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		log.Printf("RelayComm: Send failed: %v", err)
		return err
	}
	return nil
}
