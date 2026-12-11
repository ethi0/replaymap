package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Auth is a named set of credentials and TLS settings for fetching metrics.
// Secrets are read from files on every request, so a rotated token is picked up without a restart.
type Auth struct {
	BearerTokenFile string            `yaml:"bearer_token_file"`
	BasicAuth       *BasicAuth        `yaml:"basic_auth"`
	Headers         map[string]string `yaml:"headers"` // extra request headers (X-Scope-OrgID)
	TLS             TLSConfig         `yaml:"tls"`
}

type BasicAuth struct {
	Username     string `yaml:"username"`
	PasswordFile string `yaml:"password_file"`
}

type TLSConfig struct {
	CAFile     string `yaml:"ca_file"`     // CA that signed the server certificate; empty = system roots
	CertFile   string `yaml:"cert_file"`   // client certificate (mTLS)
	KeyFile    string `yaml:"key_file"`    // its key
	ServerName string `yaml:"server_name"` // name expected in the certificate; defaults to the host of the address
	Insecure   bool   `yaml:"insecure_skip_verify"`
}

func (a *Auth) validate() error {
	if a.BearerTokenFile != "" && a.BasicAuth != nil {
		return fmt.Errorf("bearer_token_file and basic_auth are mutually exclusive")
	}
	if b := a.BasicAuth; b != nil && (b.Username == "" || b.PasswordFile == "") {
		return fmt.Errorf("basic_auth needs username and password_file")
	}
	if (a.TLS.CertFile == "") != (a.TLS.KeyFile == "") {
		return fmt.Errorf("tls.cert_file and tls.key_file go together")
	}
	return nil
}

// apply adds the credentials to a request.
func (a *Auth) apply(req *http.Request) error {
	if a == nil {
		return nil
	}
	for k, v := range a.Headers {
		req.Header.Set(k, v)
	}
	if a.BearerTokenFile != "" {
		tok, err := os.ReadFile(a.BearerTokenFile)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	if b := a.BasicAuth; b != nil {
		pass, err := os.ReadFile(b.PasswordFile)
		if err != nil {
			return err
		}
		req.SetBasicAuth(b.Username, strings.TrimRight(string(pass), "\r\n"))
	}
	return nil
}

func (a *Auth) tlsConfig(serverName string) (*tls.Config, error) {
	c := &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	if a == nil {
		return c, nil
	}
	if a.TLS.ServerName != "" {
		c.ServerName = a.TLS.ServerName
	}
	c.InsecureSkipVerify = a.TLS.Insecure
	if a.TLS.CAFile != "" {
		pem, err := os.ReadFile(a.TLS.CAFile)
		if err != nil {
			return nil, err
		}
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no certificates found", a.TLS.CAFile)
		}
	}
	if cert, key := a.TLS.CertFile, a.TLS.KeyFile; cert != "" {
		// Loaded on every handshake: a renewed certificate needs no restart.
		c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			pair, err := tls.LoadX509KeyPair(cert, key)
			return &pair, err
		}
	}
	return c, nil
}

// target is a probe address: [http://|https://]host:port[/path].
type target struct {
	https            bool
	host, port, path string
}

func parseTarget(s string) (target, error) {
	var t target
	rest := s
	if r, ok := strings.CutPrefix(s, "https://"); ok {
		t.https, rest = true, r
	} else if r, ok := strings.CutPrefix(s, "http://"); ok {
		rest = r
	}
	hostport, path, _ := strings.Cut(rest, "/")
	host, port, err := net.SplitHostPort(hostport)
	if err != nil || host == "" || port == "" {
		return t, fmt.Errorf("address %q: expected host:port", s)
	}
	t.host, t.port, t.path = host, port, path
	return t, nil
}

// clients hands out HTTP clients for TLS: one per auth profile and server name, because every replica is
// dialled by IP while the certificate is checked against the name.
type clients struct {
	mu sync.Mutex
	m  map[string]*http.Client
}

func (cs *clients) get(name string, a *Auth, serverName string) (*http.Client, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	key := name + "\x00" + serverName
	if c := cs.m[key]; c != nil {
		return c, nil
	}
	conf, err := a.tlsConfig(serverName)
	if err != nil {
		return nil, err
	}
	c := &http.Client{Transport: &http.Transport{
		TLSClientConfig: conf, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 5 * time.Second,
	}}
	if cs.m == nil {
		cs.m = map[string]*http.Client{}
	}
	cs.m[key] = c
	return c, nil
}

// warner logs a problem once and then again only when its text changes or five minutes pass.
type warner struct {
	mu   sync.Mutex
	last map[string]warned
}

type warned struct {
	msg string
	at  time.Time
}

func (w *warner) warn(key, msg string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]warned{}
	}
	if p, ok := w.last[key]; ok && p.msg == msg && time.Since(p.at) < 5*time.Minute {
		return
	}
	if len(w.last) > 2000 {
		clear(w.last)
	}
	w.last[key] = warned{msg, time.Now()}
	log.Printf("%s: %s", key, msg)
}
