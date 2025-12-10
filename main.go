package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	huggingFaceURL = "https://huggingface.co"
	defaultPort    = "8080"
	defaultHost    = "0.0.0.0"
)

type Config struct {
	Port       string
	Host       string
	HFToken    string
	EnableLogs bool
}

type Mirror struct {
	config Config
	client *http.Client
}

func NewMirror(config Config) *Mirror {
	// Transport с настройками для долгих загрузок
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		DisableCompression:    true, // Не сжимать — передаём как есть
	}

	return &Mirror{
		config: config,
		client: &http.Client{
			// Без общего таймаута — загрузка может быть очень долгой
			Timeout:   0,
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (m *Mirror) log(format string, args ...any) {
	if m.config.EnableLogs {
		log.Printf(format, args...)
	}
}

func (m *Mirror) proxyRequest(w http.ResponseWriter, r *http.Request, targetURL string) {
	m.log("Proxying: %s %s -> %s", r.Method, r.URL.Path, targetURL)

	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
	if err != nil {
		http.Error(w, "Failed to create request", http.StatusInternalServerError)
		return
	}

	// Копируем заголовки
	for key, values := range r.Header {
		switch key {
		case "Host", "Accept-Encoding":
			continue
		}
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	if m.config.HFToken != "" {
		req.Header.Set("Authorization", "Bearer "+m.config.HFToken)
	}
	req.Header.Set("User-Agent", "hf-mirror/1.0")

	resp, err := m.client.Do(req)
	if err != nil {
		m.log("Error fetching %s: %v", targetURL, err)
		http.Error(w, "Failed to fetch from HuggingFace", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Handle redirects - rewrite Location header to point back to mirror
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusTemporaryRedirect {
		location := resp.Header.Get("Location")
		if location != "" {
			newLocation := m.rewriteRedirectURL(r, location)
			m.log("Redirect: %s -> %s", location, newLocation)

			for key, values := range resp.Header {
				if key == "Location" {
					continue
				}
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.Header().Set("Location", newLocation)
			w.WriteHeader(resp.StatusCode)
			return
		}
	}

	// Копируем заголовки ответа
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	w.WriteHeader(resp.StatusCode)

	// Стриминг с flush для больших файлов
	flusher, canFlush := w.(http.Flusher)

	buf := make([]byte, 256*1024) // 256KB буфер
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, writeErr := w.Write(buf[:n])
			if writeErr != nil {
				m.log("Write error: %v", writeErr)
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			m.log("Read error: %v", err)
			return
		}
	}
}

func (m *Mirror) rewriteRedirectURL(r *http.Request, location string) string {
	parsed, err := url.Parse(location)
	if err != nil {
		return location
	}

	if strings.Contains(parsed.Host, "huggingface.co") {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
			scheme = fwdProto
		}

		host := r.Host

		// CDN URLs через специальный путь
		if strings.Contains(parsed.Host, "cdn-lfs") {
			if parsed.RawQuery != "" {
				return fmt.Sprintf("%s://%s/_cdn%s?%s", scheme, host, parsed.Path, parsed.RawQuery)
			}
			return fmt.Sprintf("%s://%s/_cdn%s", scheme, host, parsed.Path)
		}

		if parsed.RawQuery != "" {
			return fmt.Sprintf("%s://%s%s?%s", scheme, host, parsed.Path, parsed.RawQuery)
		}
		return fmt.Sprintf("%s://%s%s", scheme, host, parsed.Path)
	}

	return location
}

func (m *Mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	query := r.URL.RawQuery

	m.log("Request: %s %s?%s", r.Method, path, query)

	if path == "/" || path == "/health" {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","service":"hf-mirror"}`))
		return
	}

	var targetURL string

	// CDN requests (LFS files)
	if strings.HasPrefix(path, "/_cdn/") {
		cdnPath := strings.TrimPrefix(path, "/_cdn")
		targetURL = "https://cdn-lfs.huggingface.co" + cdnPath
		if query != "" {
			targetURL += "?" + query
		}
		m.proxyRequest(w, r, targetURL)
		return
	}

	// Regular HuggingFace requests
	targetURL = huggingFaceURL + path
	if query != "" {
		targetURL += "?" + query
	}

	m.proxyRequest(w, r, targetURL)
}

func main() {
	config := Config{}

	flag.StringVar(&config.Port, "port", getEnvOrDefault("PORT", defaultPort), "Server port")
	flag.StringVar(&config.Host, "host", getEnvOrDefault("HOST", defaultHost), "Server host")
	flag.StringVar(&config.HFToken, "token", getEnvOrDefault("HF_TOKEN", ""), "HuggingFace API token")
	flag.BoolVar(&config.EnableLogs, "verbose", getEnvOrDefault("VERBOSE", "") != "", "Enable verbose logging")
	flag.Parse()

	mirror := NewMirror(config)

	addr := fmt.Sprintf("%s:%s", config.Host, config.Port)
	log.Printf("HuggingFace Mirror (proxy-only, streaming) starting on %s", addr)
	if config.HFToken != "" {
		log.Printf("Using HuggingFace token for authentication")
	}

	server := &http.Server{
		Addr:    addr,
		Handler: mirror,
		// Без таймаутов на запись — модели могут быть огромными
		ReadTimeout:  0,
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

func getEnvOrDefault(key, defaultValue string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return defaultValue
}
