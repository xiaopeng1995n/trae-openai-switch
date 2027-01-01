package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trae-switch/internal/config"
)

const (
	DefaultListenAddr = "127.0.0.1"
	DefaultListenPort = 443
)

type ProxyServer struct {
	listenAddr string
	listenPort int
	server     *http.Server
	certPEM    []byte
	keyPEM     []byte
	running    bool
	mu         sync.RWMutex
}

type ProxyStatus struct {
	Running   bool   `json:"running"`
	Address   string `json:"address"`
	Port      int    `json:"port"`
	TargetURL string `json:"targetUrl"`
}

func NewProxyServer(listenAddr string, listenPort int) *ProxyServer {
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	if listenPort == 0 {
		listenPort = DefaultListenPort
	}
	return &ProxyServer{
		listenAddr: listenAddr,
		listenPort: listenPort,
	}
}

func (p *ProxyServer) SetCertificate(certPEM, keyPEM []byte) {
	p.certPEM = certPEM
	p.keyPEM = keyPEM
}

func (p *ProxyServer) getTargetURL() string {
	provider := config.GetActiveProvider()
	if provider == nil || provider.OpenAIBase == "" {
		return "https://api.openai.com"
	}
	return provider.OpenAIBase
}

func (p *ProxyServer) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return fmt.Errorf("proxy already running")
	}

	if len(p.certPEM) == 0 || len(p.keyPEM) == 0 {
		p.mu.Unlock()
		return fmt.Errorf("certificate not set")
	}

	cert, err := tls.X509KeyPair(p.certPEM, p.keyPEM)
	if err != nil {
		p.mu.Unlock()
		return fmt.Errorf("failed to load certificate: %w", err)
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	targetBaseURL := p.getTargetURL()
	targetURL, err := url.Parse(targetBaseURL)
	if err != nil {
		p.mu.Unlock()
		return fmt.Errorf("failed to parse target URL: %w", err)
	}

	handler := newProxyHandler(targetURL, config.GetModels(), config.GetModelMapping())

	p.running = true
	p.mu.Unlock()

	addr := fmt.Sprintf("%s:%d", p.listenAddr, p.listenPort)
	listener, err := tls.Listen("tcp", addr, tlsConfig)
	if err != nil {
		p.mu.Lock()
		p.running = false
		p.mu.Unlock()
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}

	p.server = &http.Server{
		Handler: handler,
	}

	go func() {
		log.Printf("[Proxy] Server started on %s", addr)
		if err := p.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("[Proxy] Server error: %v", err)
		}
		p.mu.Lock()
		p.running = false
		p.mu.Unlock()
	}()

	return nil
}

func (p *ProxyServer) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.running {
		return nil
	}

	if p.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.server.Shutdown(ctx); err != nil {
			return fmt.Errorf("failed to shutdown server: %w", err)
		}
	}

	p.running = false
	log.Println("[Proxy] Server stopped")
	return nil
}

func (p *ProxyServer) IsRunning() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.running
}

func (p *ProxyServer) GetStatus() ProxyStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return ProxyStatus{
		Running:   p.running,
		Address:   p.listenAddr,
		Port:      p.listenPort,
		TargetURL: p.getTargetURL(),
	}
}

func CheckPortStatus(port int) (available bool, processInfo string) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	listener, err := net.Listen("tcp", addr)
	if err == nil {
		listener.Close()
		return true, ""
	}
	return false, "端口被占用"
}

func collectExposedModels(models []string, modelMapping map[string]string) []string {
	seen := make(map[string]struct{}, len(models)+len(modelMapping))
	result := make([]string, 0, len(models)+len(modelMapping))
	for _, model := range models {
		if model == "" {
			continue
		}
		if _, ok := seen[model]; ok {
			continue
		}
		seen[model] = struct{}{}
		result = append(result, model)
	}
	if len(modelMapping) > 0 {
		aliases := make([]string, 0, len(modelMapping))
		for alias := range modelMapping {
			if alias == "" {
				continue
			}
			if _, ok := seen[alias]; ok {
				continue
			}
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		result = append(result, aliases...)
	}
	return result
}

func rewriteModelInRequest(req *http.Request, modelMapping map[string]string) {
	if len(modelMapping) == 0 || req.Body == nil {
		return
	}
	ct := strings.ToLower(req.Header.Get("Content-Type"))
	if !strings.Contains(ct, "application/json") {
		return
	}
	bodyBytes, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		req.Body = io.NopCloser(bytes.NewReader(nil))
		return
	}
	restore := func(b []byte) {
		req.Body = io.NopCloser(bytes.NewReader(b))
		req.ContentLength = int64(len(b))
		req.Header.Set("Content-Length", strconv.Itoa(len(b)))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(b)), nil
		}
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		restore(bodyBytes)
		return
	}
	rawModel, ok := payload["model"]
	if !ok {
		restore(bodyBytes)
		return
	}
	var clientModel string
	if err := json.Unmarshal(rawModel, &clientModel); err != nil {
		restore(bodyBytes)
		return
	}
	targetModel, mapped := modelMapping[clientModel]
	if !mapped || targetModel == "" || targetModel == clientModel {
		restore(bodyBytes)
		return
	}
	encodedModel, err := json.Marshal(targetModel)
	if err != nil {
		restore(bodyBytes)
		return
	}
	payload["model"] = encodedModel
	updatedBytes, err := json.Marshal(payload)
	if err != nil {
		restore(bodyBytes)
		return
	}
	log.Printf("[Proxy] Model mapped: %s -> %s", clientModel, targetModel)
	restore(updatedBytes)
}

func newProxyHandler(targetURL *url.URL, models []string, modelMapping map[string]string) http.Handler {
	reverseProxy := httputil.NewSingleHostReverseProxy(targetURL)
	reverseProxy.Transport = &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: false,
		},
	}

	reverseProxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("[Proxy Error] %s %s: %v", r.Method, r.URL.Path, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(fmt.Sprintf(`{"error": {"message": "Proxy error: %v", "type": "proxy_error"}}`, err)))
	}

	reverseProxy.Director = func(req *http.Request) {
		req.URL.Scheme = targetURL.Scheme
		req.URL.Host = targetURL.Host
		req.Host = targetURL.Host

		// 处理路径前缀替换
		// 如果目标 URL 包含路径（如 /v2），我们将原始请求的 /v1 替换为该路径
		originalPath := req.URL.Path
		if targetURL.Path != "" && targetURL.Path != "/" {
			targetPath := strings.TrimSuffix(targetURL.Path, "/")
			if strings.HasPrefix(req.URL.Path, "/v1/") {
				req.URL.Path = targetPath + req.URL.Path[3:]
			} else if req.URL.Path == "/v1" {
				req.URL.Path = targetPath
			}
		}

		rewriteModelInRequest(req, modelMapping)
		log.Printf("[Proxy] %s %s -> %s://%s%s", req.Method, originalPath, req.URL.Scheme, req.URL.Host, req.URL.Path)
	}

	reverseProxy.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Set("Access-Control-Allow-Origin", "*")
		resp.Header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		resp.Header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		return nil
	}

	exposedModels := collectExposedModels(models, modelMapping)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "OPTIONS" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.WriteHeader(http.StatusOK)
			return
		}

		if r.URL.Path == "/v1/models" && r.Method == "GET" {
			modelList := make([]map[string]interface{}, 0, len(exposedModels))
			for _, model := range exposedModels {
				modelList = append(modelList, map[string]interface{}{
					"id":       model,
					"object":   "model",
					"owned_by": "custom",
				})
			}

			response := map[string]interface{}{
				"object": "list",
				"data":   modelList,
			}
			responseBytes, _ := json.Marshal(response)

			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.WriteHeader(http.StatusOK)
			w.Write(responseBytes)
			return
		}

		reverseProxy.ServeHTTP(w, r)
	})
}
