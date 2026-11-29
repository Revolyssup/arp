package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Revolyssup/arp/pkg/logger"
	"github.com/Revolyssup/arp/pkg/utils"
)

const bufferSize = 32 * 1024

// Service holds resources shared across multiple reverse proxy instances
type Service struct {
	buf      *utils.Pool[[]byte]
	log      *logger.Logger
	connPool *connPool
}

func NewService(log *logger.Logger) *Service {
	return &Service{
		buf: utils.NewPool(func() []byte {
			return make([]byte, bufferSize)
		}),
		connPool: newconnPool(log.WithComponent("connection_pooling")),
		log:      log.WithComponent("proxy_service"),
	}
}

//host:port
type Host string
type UpgradeHandler func(http.ResponseWriter, *http.Request, net.Conn, *http.Response)

type connPool struct {
	mx     sync.Mutex
	pool   map[Host][]net.Conn
	logger *logger.Logger
}

func isConnectionAlive(con net.Conn) bool {
	con.SetReadDeadline(time.Now().Add(time.Millisecond))
	oneByte := make([]byte, 1)
	_, err := con.Read(oneByte)
	if errors.Is(err, os.ErrDeadlineExceeded) { // timeout means connection is alive and idle
		con.SetReadDeadline(time.Time{}) // reset deadline after probe
		return true
	}
	return false
}
func newConnection(host string) (*net.Conn, error) {
	conn, err := net.Dial("tcp", string(host))
	if err != nil {
		return nil, err
	}
	return &conn, nil
}

func (c *connPool) Get(host Host) (*net.Conn, error) {
	c.mx.Lock()
	if conn := c.pool[host]; len(conn) != 0 {
		con := conn[0]
		if len(conn) == 1 {
			c.pool[host] = []net.Conn{}
		} else {
			c.pool[host] = c.pool[host][1:]
		}
		if isConnectionAlive(con) {
			c.mx.Unlock()
			return &con, nil
		}
		con.Close()
		c.mx.Unlock()
		return newConnection(string(host))
	}
	c.mx.Unlock()
	return newConnection(string(host))
}

func (c *connPool) Put(host Host, conn net.Conn) {
	c.mx.Lock()
	defer c.mx.Unlock()
	c.pool[host] = append(c.pool[host], conn)
}
func newconnPool(logger *logger.Logger) *connPool {
	return &connPool{
		pool:   map[Host][]net.Conn{},
		logger: logger.WithComponent("conn_pool"),
	}
}

type ReverseProxy struct {
	logger    *logger.Logger
	service   *Service
	connPool  *connPool
	targetURL *url.URL
	timeout   uint
}

func NewReverseProxy(logger *logger.Logger, service *Service, targetURL *url.URL, timeout uint) *ReverseProxy {
	return &ReverseProxy{
		logger:    logger.WithComponent("reverse_proxy"),
		service:   service,
		connPool:  service.connPool,
		targetURL: targetURL,
		timeout:   timeout,
	}
}

func (p *ReverseProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upstreamReq := r.Clone(r.Context())
	upstreamReq.URL.Scheme = p.targetURL.Scheme
	upstreamReq.URL.Host = p.targetURL.Host
	upstreamReq.Header = r.Header.Clone()
	p.roundTrip(w, r, upstreamReq)
}

// Custom round trip implementation
func (p *ReverseProxy) roundTrip(w http.ResponseWriter, r *http.Request, upstreamReq *http.Request) {
	host := Host(p.targetURL.Host)
	conn, err := p.connPool.Get(host)
	if err != nil {
		p.logger.Errorf("Failed to get connection from pool: %v", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	var upgradeHandler UpgradeHandler
	if isWebSocketUpgrade(r) {
		upgradeHandler = p.webSocketUpgradeHandler
	} else {
		//TODO: fixme: removeHopHeaders unconditionally and add new for specific upgradehandler
		removeHopHeaders(upstreamReq.Header)
	}
	connectionReusable := false
	connectionUpgraded := false
	connectionDetails := ""

	if err := upstreamReq.Write(*conn); err != nil {
		p.logger.Errorf("Failed to write request to connection: %v", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		(*conn).Close()
		return
	}

	connectionReusable, connectionUpgraded, connectionDetails = p.handleResponse(*conn, w, r, upgradeHandler)
	// we don't need to put back long lived connections like WebSocket for now.
	if connectionUpgraded {
		return
	}
	if connectionReusable {
		p.connPool.Put(host, *conn)
	} else {
		(*conn).Close()
		p.connPool.logger.Log(logger.LevelWarn, fmt.Sprintf("not reusing connection because %s", connectionDetails))
	}
}

func (p *ReverseProxy) handleResponse(conn net.Conn, w http.ResponseWriter, r *http.Request, upgradeHandler UpgradeHandler) (connectionReusable bool, connectionUpgraded bool, details string) {
	reader := bufio.NewReader(conn)
	var resp *http.Response
	var err error
	if p.timeout != 0 {
		conn.SetReadDeadline(time.Now().Add(time.Duration(time.Second * time.Duration(p.timeout))))
	}
	resp, err = http.ReadResponse(reader, r)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		p.logger.Errorf("upstream timeout %v", err)
		http.Error(w, "upstream timeout", http.StatusBadGateway)
		details = "upstream timeout"
		return
	}
	if err != nil {
		p.logger.Errorf("Failed to read response: %v", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		details = err.Error()
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols && upgradeHandler != nil {
		upgradeHandler(w, r, conn, resp)
		connectionUpgraded = true
		return
	}

	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)

	if isStreamingResponse(resp) {
		//ideally instead of simple copy and flush. httputil.ChunkedWriter can be used.
		// But for some fun reasons, I cannot use it currently.
		// TODO: Replace this with chunked writer later.
		bodyRead := p.copyAndFlush(w, resp.Body, bufferSize)
		if bodyRead {
			connectionReusable = true
		} else {
			details = "body not read completely"
		}
	} else {
		buf := p.service.buf.Get()
		defer p.service.buf.Put(buf)
		_, err := io.CopyBuffer(w, resp.Body, buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			p.logger.Errorf("upstream timeout %v", err)
			http.Error(w, "upstream timeout", http.StatusBadGateway)
			details = "upstream timeout"
			return
		}
		if err != nil {
			details = err.Error()
		} else {
			connectionReusable = true
		}
	}
	return !resp.Close && connectionReusable, false, ""
}

func (p *ReverseProxy) webSocketUpgradeHandler(w http.ResponseWriter, r *http.Request, conn net.Conn, resp *http.Response) {
	defer conn.Close()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		p.logger.Error("Hijacking not supported")
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		p.logger.Errorf("Failed to hijack connection: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer clientConn.Close()

	responseLine := fmt.Sprintf("HTTP/1.1 %d %s\r\n", resp.StatusCode, resp.Status)
	if _, err := clientConn.Write([]byte(responseLine)); err != nil {
		p.logger.Errorf("Failed to write response line: %v", err)
		return
	}

	for key, values := range resp.Header {
		for _, value := range values {
			headerLine := fmt.Sprintf("%s: %s\r\n", key, value)
			if _, err := clientConn.Write([]byte(headerLine)); err != nil {
				p.logger.Errorf("Failed to write header %s: %v", key, err)
				return
			}
		}
	}

	if _, err := clientConn.Write([]byte("\r\n")); err != nil {
		p.logger.Errorf("Failed to write header terminator: %v", err)
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		io.Copy(conn, clientConn)
	}()

	go func() {
		defer wg.Done()
		io.Copy(clientConn, conn)
	}()

	wg.Wait()
}

func (p *ReverseProxy) copyAndFlush(dst http.ResponseWriter, src io.Reader, bufferSize int) (bodyReadCompletely bool) {
	flusher, hasFlusher := dst.(http.Flusher)
	buf := make([]byte, bufferSize)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return
			}

			if hasFlusher {
				flusher.Flush()
			}
		}

		if err != nil {
			if err != io.EOF {
				p.logger.Infof("Copy error: %v", err)
			} else {
				bodyReadCompletely = true
			}
			return
		}
	}
}

func removeHopHeaders(header http.Header) {
	hopHeaders := []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	}
	for _, h := range hopHeaders {
		header.Del(h)
	}
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.ToLower(r.Header.Get("Upgrade")) == "websocket" &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

func isStreamingResponse(resp *http.Response) bool {
	// Check for chunked transfer encoding
	if resp.TransferEncoding != nil {
		for _, enc := range resp.TransferEncoding {
			if strings.ToLower(enc) == "chunked" {
				return true
			}
		}
	}
	// Check for specific content types that typically stream
	contentType := resp.Header.Get("Content-Type")
	streamingTypes := []string{
		"text/event-stream",
		"application/stream+json",
	}
	for _, streamType := range streamingTypes {
		if strings.Contains(contentType, streamType) {
			return true
		}
	}
	return false
}
