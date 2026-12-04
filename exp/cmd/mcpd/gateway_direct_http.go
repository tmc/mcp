package main

import (
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// directHTTP forwards the backend's wire protocol, including extension methods
// unknown to the gateway. The backend owns its HTTP sessions.
func directHTTP(endpoint string) http.Handler {
	target, err := url.Parse(endpoint)
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "invalid backend URL", http.StatusBadGateway)
		})
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			u := *target
			p.Out.URL = &u
			p.Out.Host = u.Host
			p.Out.Trailer = nil
			// Keep MCP transport headers, including extension routing headers.
			// Credentials and cookies belong to the gateway's origin.
			for key := range p.Out.Header {
				switch key {
				case "Accept", "Content-Type", "Content-Encoding", "Cache-Control", "Last-Event-Id":
				default:
					if !strings.HasPrefix(key, "Mcp-") {
						p.Out.Header.Del(key)
					}
				}
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del("Set-Cookie")
			r.Trailer = nil
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "backend unavailable", http.StatusBadGateway)
		},
		// Transport errors may contain upstream data. The route logs method outcomes.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodGet, http.MethodDelete:
			proxy.ServeHTTP(w, r)
		default:
			w.Header().Set("Allow", "POST, GET, DELETE")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}
