// Command access keeps Argus on loopback behind Itegro's Cloudflare Access application.
package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

func main() {
	team := strings.TrimSuffix(strings.TrimPrefix(os.Getenv("AQT_RIG_HUB_ACCESS_TEAM"), "https://"), "/")
	team = strings.TrimSuffix(team, ".cloudflareaccess.com")
	aud := os.Getenv("AQT_RIG_HUB_ACCESS_AUD")
	if !regexp.MustCompile("^[a-zA-Z0-9-]+$").MatchString(team) || !regexp.MustCompile("^[0-9a-f]{32,128}$").MatchString(aud) {
		log.Fatal("Set the Cloudflare Access team and application audience")
	}
	verifier := &accessVerifier{
		team: "https://" + team + ".cloudflareaccess.com",
		aud:  aud, now: time.Now, client: &http.Client{Timeout: 8 * time.Second},
	}
	server := &http.Server{
		Addr:              ":8080",
		Handler:           gateway(verifier, &url.URL{Scheme: "http", Host: "127.0.0.1:8787"}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

func gateway(verifier *accessVerifier, target *url.URL) http.Handler {
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Header.Del(accessHeader)
		r.Out.Header.Del("X-Rig-Hub-Proxy")
		r.Out.Header.Del("Cookie")
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/healthz":
			r.Header.Del("Authorization")
		// Rig reports and the CLIProxy observer bring their own bearer token, which Argus checks.
		case r.Method == http.MethodPost && (r.URL.EscapedPath() == "/api/report" || r.URL.EscapedPath() == "/api/router/observe"):
		default:
			if err := verifier.verify(r.Context(), r.Header.Get(accessHeader)); err != nil {
				http.Error(w, "Cloudflare Access required", http.StatusForbidden)
				return
			}
			r.Header.Del("Authorization")
		}
		proxy.ServeHTTP(w, r)
	})
}
