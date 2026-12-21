package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// The host selects the cache. Never use a job's Host header,
// environment proxy, or repository name to decide where to send requests.
func serveCache(socket string, port int, buildCache bool) (*http.Server, error) {
	target := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	transport := &http.Transport{ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second}
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Header.Del("Authorization")
		r.Out.Header.Del("Cookie")
	}}
	mux := http.NewServeMux()
	for _, route := range []string{"GET /health", "GET /goproxy/", "GET /npm/"} {
		mux.Handle(route, proxy)
	}
	if buildCache {
		mux.Handle("GET /buildcache/{id}", proxy)
		mux.Handle("PUT /buildcache/{id}", proxy)
	} else {
		grant := filepath.Join(filepath.Dir(socket), "cache-grant")
		scoped := func(w http.ResponseWriter, r *http.Request) {
			data, err := os.ReadFile(grant)
			job, namespace, ok := strings.Cut(string(data), " ")
			if err != nil || !ok || job != r.PathValue("job") || len(namespace) != 32 {
				http.NotFound(w, r)
				return
			}
			// content-cache indexes actions by hex ID. A fixed-width pipeline
			// prefix keeps identical actions separate across trusted projects.
			r.URL.Path = "/buildcache/" + namespace + r.PathValue("id")
			r.URL.RawPath = ""
			proxy.ServeHTTP(w, r)
		}
		mux.HandleFunc("GET /jobs/{job}/buildcache/{id}", scoped)
		mux.HandleFunc("PUT /jobs/{job}/buildcache/{id}", scoped)
		if os.Getenv("CREDENTIALS_DIRECTORY") != "" {
			if err := registerGarage(mux, filepath.Dir(socket), "127.0.0.1:19392"); err != nil {
				return nil, err
			}
		}
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path.Clean(r.URL.Path) != r.URL.Path {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})}
	go func() {
		if err := srv.Serve(listener); err != http.ErrServerClosed {
			log.Printf("serving content-cache socket: %v", err)
		}
		transport.CloseIdleConnections()
	}()
	return srv, nil
}
