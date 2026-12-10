// Package receiver provides the bounded, local native-OTLP Copilot ingress.
package receiver

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/agentfiles"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

type Options struct {
	Config                                                         config.Config
	ConfigFile                                                     string
	Address, CertFile, KeyFile, StateDir, LocalToken               string
	MemoryMaxBytes, TraceMaxBytes, RequestMaxBytes                 int64
	MaxReceivers, MaxConnections, MaxIdentities, MaxAttempts       int
	IncompleteTTL, DedupTTL, BatchTimeout, RetryDelay, SettleDelay time.Duration
	AllowHTTP                                                      bool
	HTTPClient                                                     *http.Client
	Now                                                            func() time.Time
}
type counters struct {
	AcceptedRequests, AcceptedSpans, FilteredSpans, Duplicates, RejectedRequests, UploadAttempts, UploadFailures, CompletedBatches atomic.Uint64
	DroppedSpans, DroppedBatches, DroppedTraceBatches, DroppedMetricBatches, IncompleteSpans, LateSpans                            atomic.Uint64
}
type Receiver struct {
	admissionClosed           atomic.Bool
	embedded                  bool
	o                         Options
	lock                      *os.File
	cfgMu, stateMu, processMu sync.Mutex
	cfg                       config.Config
	configMtime               time.Time
	stats                     counters
	readSlots                 chan struct{}
	wake                      chan struct{}
	ctx                       context.Context
	cancel                    context.CancelFunc
	worker                    sync.WaitGroup
	client                    *http.Client
	actualAddress             string
	closeOnce                 sync.Once
	traces                    map[string]*traceBuffer
	seen                      map[string]identity
	expiry                    expiryQueue
	batches                   map[string]*batch
	used                      int64
	lastError                 string
}

func Open(o Options) (*Receiver, error) {
	token := o.LocalToken
	if token == "" {
		token = o.Config.Receiver.Token
	}
	if len(token) < 16 {
		return nil, errors.New("Copilot local receiver token is missing")
	}
	if o.StateDir == "" {
		o.StateDir = o.Config.StateDir
	}
	if o.StateDir == "" {
		return nil, errors.New("Copilot state directory is required")
	}
	if o.Address == "" {
		o.Address = "127.0.0.1:0"
	}
	if o.MemoryMaxBytes <= 0 {
		o.MemoryMaxBytes = 16 << 20
	}
	if o.TraceMaxBytes <= 0 {
		o.TraceMaxBytes = 8 << 20
	}
	if o.RequestMaxBytes <= 0 {
		o.RequestMaxBytes = 8 << 20
	}
	if o.MaxReceivers <= 0 {
		o.MaxReceivers = 1
	}
	if o.MaxReceivers > 2 {
		o.MaxReceivers = 2
	}
	if o.MaxConnections <= 0 {
		o.MaxConnections = 16
	}
	if o.MaxIdentities <= 0 {
		o.MaxIdentities = 10000
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.MaxAttempts > 3 {
		o.MaxAttempts = 3
	}
	if o.IncompleteTTL <= 0 {
		o.IncompleteTTL = 10 * time.Minute
	}
	if o.DedupTTL <= 0 {
		o.DedupTTL = 5 * time.Minute
	}
	if o.BatchTimeout <= 0 {
		o.BatchTimeout = 30 * time.Second
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = time.Second
	}
	if o.SettleDelay == 0 {
		o.SettleDelay = time.Second
	}
	if o.SettleDelay < 0 {
		o.SettleDelay = 0
	}
	if o.Config.MaxChars <= 0 {
		o.Config.MaxChars = config.DefaultMaxChars
	}
	if o.Config.CaptureContent == "" {
		o.Config.CaptureContent = "preview"
	}
	if err := os.MkdirAll(o.StateDir, 0700); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(o.StateDir, "receiver.stopped")); err == nil {
		return nil, errors.New("Copilot receiver is stopped; enable before starting")
	}
	lock, err := acquireLock(o.StateDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Receiver{o: o, cfg: o.Config, lock: lock, ctx: ctx, cancel: cancel, readSlots: make(chan struct{}, o.MaxReceivers), wake: make(chan struct{}, 1), traces: map[string]*traceBuffer{}, seen: map[string]identity{}, batches: map[string]*batch{}}
	if o.ConfigFile != "" {
		if st, e := os.Stat(o.ConfigFile); e == nil {
			r.configMtime = st.ModTime()
		}
	}
	r.client = o.HTTPClient
	if r.client == nil {
		r.client = &http.Client{Timeout: 10 * time.Second}
	}
	return r, nil
}
func (r *Receiver) now() time.Time {
	if r.o.Now != nil {
		return r.o.Now()
	}
	return time.Now()
}
func (r *Receiver) config() config.Config {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	if r.o.ConfigFile != "" {
		st, err := os.Stat(r.o.ConfigFile)
		if err != nil {
			r.cfg.Enabled = false
			r.configMtime = time.Time{}
			return r.cfg
		}
		if !st.ModTime().Equal(r.configMtime) {
			body, e := os.ReadFile(r.o.ConfigFile)
			if e != nil || !json.Valid(body) {
				r.cfg.Enabled = false
				r.configMtime = time.Time{}
				return r.cfg
			}
			r.cfg = config.Resolve(config.ResolveOptions{ConfigFile: r.o.ConfigFile})
			r.configMtime = st.ModTime()
		}
	}
	return r.cfg
}
func privacyKey(c config.Config) string {
	return privacy.NewCollector("copilot", c.CaptureContent, c.MaxChars).Revision()
}
func (r *Receiver) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}
func (r *Receiver) Close() error {
	r.closeOnce.Do(func() {
		r.cancel()
		r.worker.Wait()
		r.stateMu.Lock()
		r.traces = nil
		r.batches = nil
		r.seen = nil
		r.expiry = nil
		r.used = 0
		r.stateMu.Unlock()
		if r.lock != nil {
			_ = r.lock.Close()
		}
	})
	return nil
}

func (r *Receiver) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", r.health)
	for _, prefix := range []string{"", "/cli", "/vscode"} {
		mux.HandleFunc(prefix+"/v1/traces", r.receive)
		mux.HandleFunc(prefix+"/v1/metrics", r.receive)
	}
	return mux
}
func (r *Receiver) receive(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	cfg := r.config()
	token := r.o.LocalToken
	if token == "" {
		token = cfg.Receiver.Token
	}
	if len(token) < 16 || subtle.ConstantTimeCompare([]byte(req.Header.Get("X-Obs-Copilot-Token")), []byte(token)) != 1 {
		http.Error(w, "local token required", 401)
		return
	}
	if !cfg.Enabled {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "Copilot collection is disabled", 503)
		return
	}
	wait := time.NewTimer(250 * time.Millisecond)
	defer wait.Stop()
	select {
	case r.readSlots <- struct{}{}:
		defer func() { <-r.readSlots }()
	case <-req.Context().Done():
		return
	case <-wait.C:
		r.reject(w, 429, "Copilot receiver is busy")
		return
	}
	if req.ContentLength > r.o.RequestMaxBytes {
		r.reject(w, 413, "OTLP request exceeds byte limit")
		return
	}
	if strings.Split(req.Header.Get("Content-Type"), ";")[0] != "application/json" {
		r.reject(w, 415, "Copilot receiver requires OTLP HTTP JSON")
		return
	}
	limited := http.MaxBytesReader(w, req.Body, r.o.RequestMaxBytes)
	var reader io.Reader = limited
	if req.Header.Get("Content-Encoding") == "gzip" {
		g, err := gzip.NewReader(limited)
		if err != nil {
			r.reject(w, 400, "invalid gzip body")
			return
		}
		defer g.Close()
		reader = g
	} else if req.Header.Get("Content-Encoding") != "" && req.Header.Get("Content-Encoding") != "identity" {
		r.reject(w, 415, "unsupported content encoding")
		return
	}
	body, err := io.ReadAll(io.LimitReader(reader, r.o.RequestMaxBytes+1))
	if err != nil || int64(len(body)) > r.o.RequestMaxBytes {
		r.reject(w, 413, "OTLP decoded body exceeds byte limit")
		return
	}
	if strings.HasSuffix(req.URL.Path, "/metrics") {
		if !json.Valid(body) {
			r.reject(w, 400, "invalid OTLP JSON")
			return
		}
		success(w)
		return
	}
	records, filtered, err := decodeRecords(body, cfg)
	if err != nil {
		r.reject(w, 400, err.Error())
		return
	}
	r.stats.FilteredSpans.Add(uint64(filtered))
	entrypoint := req.Header.Get("X-Obs-Copilot-Entrypoint")
	if entrypoint != "cli" && entrypoint != "vscode" {
		entrypoint = ""
	}
	if strings.HasPrefix(req.URL.Path, "/vscode/") {
		entrypoint = "vscode"
	}
	if strings.HasPrefix(req.URL.Path, "/cli/") {
		entrypoint = "cli"
	}
	if entrypoint != "" {
		for i := range records {
			records[i].Attributes["copilot.entrypoint"] = entrypoint
		}
	}
	accepted, duplicates, err := r.ingest(records)
	if err != nil {
		status := 500
		if errors.Is(err, ErrCapacity) {
			status = 503
		}
		if errors.Is(err, ErrConflict) {
			status = 409
		}
		r.reject(w, status, "Copilot data could not be accepted within the memory budget")
		return
	}
	r.stats.AcceptedRequests.Add(1)
	r.stats.AcceptedSpans.Add(uint64(accepted))
	r.stats.Duplicates.Add(uint64(duplicates))
	if accepted > 0 {
		r.notify()
	}
	success(w)
}
func success(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "{}")
}
func (r *Receiver) reject(w http.ResponseWriter, status int, message string) {
	r.stats.RejectedRequests.Add(1)
	if status == 429 || status == 503 {
		w.Header().Set("Retry-After", "5")
	}
	http.Error(w, message, status)
}

func (r *Receiver) health(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "GET required", 405)
		return
	}
	h := map[string]any{"target": "copilot", "transport": "native-otlp", "storage": "memory", "restartRecovery": false, "acceptedRequests": r.stats.AcceptedRequests.Load(), "acceptedSpans": r.stats.AcceptedSpans.Load(), "filteredSpans": r.stats.FilteredSpans.Load(), "duplicates": r.stats.Duplicates.Load(), "rejectedRequests": r.stats.RejectedRequests.Load(), "uploadAttempts": r.stats.UploadAttempts.Load(), "uploadFailures": r.stats.UploadFailures.Load(), "completedBatches": r.stats.CompletedBatches.Load(), "droppedSpans": r.stats.DroppedSpans.Load(), "droppedBatches": r.stats.DroppedBatches.Load(), "droppedTraceBatches": r.stats.DroppedTraceBatches.Load(), "droppedMetricBatches": r.stats.DroppedMetricBatches.Load(), "incompleteSpans": r.stats.IncompleteSpans.Load(), "lateSpans": r.stats.LateSpans.Load(), "memoryMaxBytes": r.o.MemoryMaxBytes, "traceMaxBytes": r.o.TraceMaxBytes, "requestMaxBytes": r.o.RequestMaxBytes, "incompleteTTLSeconds": r.o.IncompleteTTL.Seconds(), "dedupTTLSeconds": r.o.DedupTTL.Seconds(), "batchTimeoutSeconds": r.o.BatchTimeout.Seconds(), "maxAttemptsPerSignal": r.o.MaxAttempts, "maxIdentities": r.o.MaxIdentities}
	r.stateMu.Lock()
	n := 0
	for _, t := range r.traces {
		n += len(t.Records)
	}
	h["address"] = r.actualAddress
	h["pendingBytes"] = r.used
	h["pendingRecords"] = n
	h["pendingBatches"] = len(r.batches)
	h["identities"] = len(r.seen)
	h["lastError"] = r.lastError
	r.stateMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h)
}

func (r *Receiver) Run(ctx context.Context) error {
	if !r.o.AllowHTTP && (r.o.CertFile == "" || r.o.KeyFile == "") {
		return errors.New("Copilot receiver requires a TLS certificate and key")
	}
	host, _, err := net.SplitHostPort(r.o.Address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("Copilot receiver must listen on loopback")
	}
	var certificate tls.Certificate
	if !r.o.AllowHTTP {
		certificate, err = tls.LoadX509KeyPair(r.o.CertFile, r.o.KeyFile)
		if err != nil {
			return err
		}
	}
	listener, err := net.Listen("tcp", r.o.Address)
	if err != nil {
		return err
	}
	r.stateMu.Lock()
	r.actualAddress = listener.Addr().String()
	r.stateMu.Unlock()
	limited := &limitedListener{Listener: listener, slots: make(chan struct{}, r.o.MaxConnections), done: make(chan struct{})}
	var serving net.Listener = limited
	scheme := "http"
	if !r.o.AllowHTTP {
		serving = tls.NewListener(limited, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}})
		scheme = "https"
	}
	server := &http.Server{Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	ready := map[string]any{"target": "copilot", "pid": os.Getpid(), "address": r.actualAddress, "endpoint": scheme + "://" + r.actualAddress, "transport": "native-otlp"}
	if err := os.WriteFile(filepath.Join(r.o.StateDir, "receiver-ready.json"), encoded(ready), 0600); err != nil {
		_ = limited.Close()
		return err
	}
	fmt.Fprintf(os.Stdout, "Copilot native OTLP receiver is listening on %s://%s\n", scheme, r.actualAddress)
	r.worker.Add(1)
	go func() { defer r.worker.Done(); r.work() }()
	served := make(chan error, 1)
	go func() { served <- server.Serve(serving) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var runErr error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case err := <-served:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				runErr = err
			}
			break loop
		case <-ticker.C:
			if _, err := os.Stat(filepath.Join(r.o.StateDir, "receiver.stopped")); err == nil {
				break loop
			}
		}
	}
	r.cancel()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		_ = server.Close()
	}
	_ = limited.Close()
	r.worker.Wait()
	_ = os.Remove(filepath.Join(r.o.StateDir, "receiver-ready.json"))
	return runErr
}

func (r *Receiver) work() {
	for r.ctx.Err() == nil {
		if r.config().Enabled {
			for i := 0; i < 8; i++ {
				r.processMu.Lock()
				a, _ := r.prepareOne()
				b, _ := r.uploadOne()
				r.processMu.Unlock()
				if !a && !b {
					break
				}
			}
		}
		timer := time.NewTimer(r.nextDelay())
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return
		case <-r.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}
func (r *Receiver) ProcessOnce() error {
	if !r.config().Enabled {
		return nil
	}
	r.processMu.Lock()
	defer r.processMu.Unlock()
	if _, err := r.prepareOne(); err != nil {
		return err
	}
	_, err := r.uploadOne()
	return err
}
func (r *Receiver) nextDelay() time.Duration {
	if !r.config().Enabled {
		return time.Second
	}
	now := r.now()
	due := now.Add(time.Second)
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	for _, t := range r.traces {
		if t.Due.Before(due) {
			due = t.Due
		}
		if expiry := t.Last.Add(r.o.IncompleteTTL); expiry.Before(due) {
			due = expiry
		}
	}
	for _, b := range r.batches {
		if b.Next.Before(due) {
			due = b.Next
		}
		if b.Deadline.Before(due) {
			due = b.Deadline
		}
	}
	if d := due.Sub(now); d > 10*time.Millisecond {
		return d
	}
	return 10 * time.Millisecond
}

func RunCLI(args []string) int {
	fs := flag.NewFlagSet("serve copilot", flag.ContinueOnError)
	var file, address string
	fs.StringVar(&file, "config", "", "Copilot configuration file")
	fs.StringVar(&address, "listen", "", "Override the loopback listen address")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return 2
	}
	if file == "" {
		home, _ := os.UserHomeDir()
		file = agentfiles.ConfigPath(home, "copilot")
	}
	cfg := config.Resolve(config.ResolveOptions{ConfigFile: file})
	if !cfg.Receiver.Enabled {
		fmt.Fprintln(os.Stderr, "Copilot native OTLP receiver is not configured; run install copilot first")
		return 1
	}
	if address == "" {
		address = cfg.Receiver.Listen
	}
	if len(cfg.Receiver.Token) < 16 {
		fmt.Fprintln(os.Stderr, "Copilot local receiver token is missing")
		return 1
	}
	r, err := Open(Options{Config: cfg, ConfigFile: file, Address: address, CertFile: cfg.Receiver.CertFile, KeyFile: cfg.Receiver.KeyFile, StateDir: cfg.StateDir, AllowHTTP: strings.HasPrefix(cfg.Receiver.Endpoint, "http://")})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer r.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err = r.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func Stop(stateDir string) (func(), error) {
	if _, err := os.Stat(stateDir); os.IsNotExist(err) {
		return func() {}, nil
	}
	if err := os.WriteFile(filepath.Join(stateDir, "receiver.stopped"), []byte("stopped\n"), 0600); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		lock, err := acquireLock(stateDir)
		if err == nil {
			return func() { _ = lock.Close() }, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("Copilot receiver has not stopped; managed data was retained")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type limitedListener struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}
type limitedConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (l *limitedListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConn{Conn: c, release: func() { <-l.slots }}, nil
}
func (l *limitedListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}
func (c *limitedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }

func digest(v []byte) string { s := sha256.Sum256(v); return hex.EncodeToString(s[:]) }

// AllowStart is for an explicit install, update or enable operation. Prompt
// Hooks never remove a stop marker, so they cannot race removal into a restart.
func AllowStart(stateDir string) error {
	err := os.Remove(filepath.Join(stateDir, "receiver.stopped"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
