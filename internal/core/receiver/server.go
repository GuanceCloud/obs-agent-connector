package receiver

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const ServiceName = "obs-agent-connector-receiver"

// Bound decoded-object amplification independently of the encoded byte limit.
// These limits apply to validation only; accepted bytes are forwarded intact.
const maxPayloadFields = 131072
const maxPayloadDepth = 64

var errPayloadComplexity = errors.New("OTLP request exceeds decoder complexity limit")

// Stats counts requests, except PartialRejected, which counts rejected signal
// items reported by the destination. Queue includes validating and in-flight
// requests, not just requests waiting for a worker.
type Stats struct {
	Accepted        uint64 `json:"accepted"`
	Exported        uint64 `json:"exported"`
	Processed       uint64 `json:"processed"`
	Failed          uint64 `json:"failed"`
	Dropped         uint64 `json:"dropped"`
	Retried         uint64 `json:"retried"`
	Rejected        uint64 `json:"rejected"`
	PartialRejected uint64 `json:"partial_rejected"`
	QueueRequests   int    `json:"queue_requests"`
	QueueBytes      int64  `json:"queue_bytes"`
}

type exportJob struct {
	signal, contentType string
	consumer            string
	body                []byte
}

// Server accepts standard OTLP/HTTP payloads without changing their semantics.
// A success response acknowledges an in-memory enqueue, not backend delivery.
type Server struct {
	cfg             Config
	client          *http.Client
	transport       *http.Transport
	jobs            chan exportJob
	validationSlots chan struct{}
	workerCtx       context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	closeOnce       sync.Once
	processorClose  sync.Once
	processors      map[string]Processor
	mu              sync.Mutex
	accepting       bool
	served          bool
	stats           Stats
	httpServer      *http.Server
}

func ConfigFingerprint(c Config) string {
	body, _ := json.Marshal(c.WithDefaults())
	hash := sha256.Sum256(body)
	return hex.EncodeToString(hash[:16])
}

func New(c Config, registered ...map[string]Processor) (*Server, error) {
	c = c.WithDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !c.Active() {
		return nil, errors.New("receiver is disabled")
	}
	if err := c.ValidateFiles(); err != nil {
		return nil, err
	}
	processors := map[string]Processor{}
	for name, consumer := range c.Consumers {
		if !consumer.Enabled {
			continue
		}
		if len(registered) == 0 || registered[0][name] == nil {
			return nil, errors.New("receiver consumer processor is not registered: " + name)
		}
		processors[name] = registered[0][name]
	}
	// Keep configuration immutable even if a caller changes its original map.
	headers := make(map[string]string, len(c.Headers))
	for key, value := range c.Headers {
		headers[key] = value
	}
	c.Headers = headers
	consumers := make(map[string]Consumer, len(c.Consumers))
	for name, consumer := range c.Consumers {
		consumers[name] = consumer
	}
	c.Consumers = consumers
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		body, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, errors.New("cannot read receiver destination CA file")
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(body) {
			return nil, errors.New("invalid receiver destination CA file")
		}
		tlsConfig.RootCAs = pool
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment, TLSClientConfig: tlsConfig,
		MaxIdleConns: c.Workers, MaxIdleConnsPerHost: c.Workers,
		MaxConnsPerHost: c.Workers, IdleConnTimeout: 30 * time.Second,
		ResponseHeaderTimeout: time.Duration(c.TimeoutMS) * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cfg: c, transport: transport, workerCtx: ctx, cancel: cancel,
		jobs: make(chan exportJob, c.QueueCapacity), validationSlots: make(chan struct{}, c.Workers), done: make(chan struct{}), accepting: true, processors: processors}
	s.client = &http.Client{Transport: transport, Timeout: time.Duration(c.TimeoutMS) * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var workers sync.WaitGroup
	for n := 0; n < c.Workers; n++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range s.jobs {
				if s.workerCtx.Err() != nil {
					s.finish(job, false, 0)
					continue
				}
				ok, rejected := s.export(job)
				s.finish(job, ok, rejected)
			}
		}()
	}
	go func() { workers.Wait(); transport.CloseIdleConnections(); close(s.done) }()
	return s, nil
}

func (s *Server) Stats() Stats { s.mu.Lock(); defer s.mu.Unlock(); return s.stats }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.health)
	for _, signal := range []string{"traces", "metrics", "logs"} {
		kind := signal
		mux.HandleFunc("/v1/"+kind, func(w http.ResponseWriter, req *http.Request) { s.receive("", kind, w, req) })
		for consumer := range s.processors {
			name := consumer
			mux.HandleFunc("/agents/"+name+"/v1/"+kind, func(w http.ResponseWriter, req *http.Request) { s.receive(name, kind, w, req) })
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if s.cfg.AuthToken != "" && subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte("Bearer "+s.cfg.AuthToken)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			s.reject(w, req, http.StatusUnauthorized, "receiver authentication required")
			return
		}
		mux.ServeHTTP(w, req)
	})
}

func (s *Server) health(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		s.reject(w, req, http.StatusMethodNotAllowed, "GET required")
		return
	}
	s.mu.Lock()
	ready, stats := s.accepting, s.stats
	s.mu.Unlock()
	status := "ready"
	if !ready {
		status = "stopping"
	}
	w.Header().Set("Content-Type", "application/json")
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	consumerStatus := map[string]string{}
	for name, p := range s.processors {
		consumerStatus[name] = "ready"
		if ready, ok := p.(interface{ Available() bool }); ok && !ready.Available() {
			consumerStatus[name] = "unavailable"
		}
	}
	_ = json.NewEncoder(w).Encode(struct {
		Service     string            `json:"service"`
		Status      string            `json:"status"`
		Fingerprint string            `json:"fingerprint"`
		Stats       Stats             `json:"stats"`
		Consumers   map[string]string `json:"consumers,omitempty"`
	}{ServiceName, status, ConfigFingerprint(s.cfg), stats, consumerStatus})
}

func (s *Server) reserve() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.accepting || s.stats.QueueRequests >= s.cfg.QueueCapacity || s.stats.QueueBytes > s.cfg.MaxQueueBytes-s.cfg.MaxRequestBytes {
		return false
	}
	s.stats.QueueRequests++
	s.stats.QueueBytes += s.cfg.MaxRequestBytes
	return true
}

func (s *Server) releaseReservation() {
	s.mu.Lock()
	s.stats.QueueRequests--
	s.stats.QueueBytes -= s.cfg.MaxRequestBytes
	s.mu.Unlock()
}

func (s *Server) receive(consumer, signal string, w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		s.reject(w, req, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if consumer == "" && (!s.cfg.Enabled || s.cfg.SignalEndpoint(signal) == "") {
		s.reject(w, req, http.StatusNotFound, "signal destination is not configured")
		return
	}
	if p, ok := s.processors[consumer].(interface{ Available() bool }); ok && !p.Available() {
		w.Header().Set("Retry-After", "1")
		s.reject(w, req, http.StatusServiceUnavailable, "integration processor is unavailable")
		return
	}
	contentType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || (contentType != "application/json" && contentType != "application/x-protobuf") {
		s.reject(w, req, http.StatusUnsupportedMediaType, "OTLP JSON or Protobuf required")
		return
	}
	encoding := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "gzip" {
		s.reject(w, req, http.StatusUnsupportedMediaType, "unsupported content encoding")
		return
	}
	if req.ContentLength > s.cfg.MaxRequestBytes {
		s.reject(w, req, http.StatusRequestEntityTooLarge, "request exceeds receiver limit")
		return
	}
	select {
	case s.validationSlots <- struct{}{}:
		defer func() { <-s.validationSlots }()
	case <-req.Context().Done():
		s.reject(w, req, http.StatusRequestTimeout, "request canceled before validation")
		return
	default:
		// Do not park handlers behind slow uploads or expensive validation.
		// The producer can retry within its own bounded export policy.
		w.Header().Set("Retry-After", "1")
		s.reject(w, req, http.StatusServiceUnavailable, "receiver validation capacity is full")
		return
	}
	if !s.reserve() {
		w.Header().Set("Retry-After", "1")
		s.reject(w, req, http.StatusServiceUnavailable, "receiver queue is full or stopping")
		return
	}
	reserved := true
	defer func() {
		if reserved {
			s.releaseReservation()
		}
	}()
	compressed := http.MaxBytesReader(w, req.Body, s.cfg.MaxRequestBytes)
	defer compressed.Close()
	var reader io.Reader = compressed
	if encoding == "gzip" {
		z, err := gzip.NewReader(compressed)
		if err != nil {
			s.reject(w, req, http.StatusBadRequest, "invalid gzip request")
			return
		}
		defer z.Close()
		reader = z
	}
	body, err := io.ReadAll(io.LimitReader(reader, s.cfg.MaxRequestBytes+1))
	var tooLarge *http.MaxBytesError
	if int64(len(body)) > s.cfg.MaxRequestBytes || errors.As(err, &tooLarge) {
		s.reject(w, req, http.StatusRequestEntityTooLarge, "request exceeds receiver limit")
		return
	}
	if err != nil {
		s.reject(w, req, http.StatusBadRequest, "cannot read OTLP request")
		return
	}
	count, err := validatePayload(signal, contentType, body)
	if err != nil {
		if errors.Is(err, errPayloadComplexity) {
			s.reject(w, req, http.StatusRequestEntityTooLarge, "request exceeds receiver decoder complexity limit")
			return
		}
		s.reject(w, req, http.StatusBadRequest, "invalid OTLP request")
		return
	}
	s.mu.Lock()
	if !s.accepting {
		s.mu.Unlock()
		s.reject(w, req, http.StatusServiceUnavailable, "receiver is stopping")
		return
	}
	s.stats.Accepted++
	if count > 0 {
		s.stats.QueueBytes -= s.cfg.MaxRequestBytes - int64(len(body))
		// The request reservation includes queue and in-flight jobs, so this
		// buffered send cannot block while the queue is accepting requests.
		s.jobs <- exportJob{signal: signal, contentType: contentType, body: body, consumer: consumer}
		reserved = false
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	if contentType == "application/json" {
		_, _ = w.Write([]byte("{}"))
	}
}

func validatePayload(signal, contentType string, body []byte) (int, error) {
	var message proto.Message
	switch signal {
	case "traces":
		message = &traces.ExportTraceServiceRequest{}
	case "metrics":
		message = &metrics.ExportMetricsServiceRequest{}
	case "logs":
		message = &logs.ExportLogsServiceRequest{}
	default:
		return 0, errors.New("unsupported signal")
	}
	var err error
	if contentType == "application/json" {
		// OTLP JSON represents trace/span IDs as hex, unlike ordinary ProtoJSON
		// bytes fields. One bounded walk checks both IDs and structural cost,
		// including unknown fields. The official decoder still validates all
		// known field types; neither pass changes the forwarded bytes.
		decoder := &boundedJSONDecoder{Decoder: json.NewDecoder(bytes.NewReader(body)), remaining: maxPayloadFields}
		decoder.UseNumber()
		if err = checkJSONIDs(decoder, message.ProtoReflect().Descriptor()); err != nil {
			return 0, err
		}
		if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
			if err != nil {
				return 0, err
			}
			return 0, errors.New("unexpected trailing OTLP JSON")
		}
		err = (protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 64}).Unmarshal(body, message)
	} else {
		budget := maxPayloadFields
		if err = checkProtoComplexity(body, message.ProtoReflect().Descriptor(), 0, &budget); err != nil {
			return 0, err
		}
		err = (proto.UnmarshalOptions{RecursionLimit: 64}).Unmarshal(body, message)
	}
	if err != nil {
		return 0, err
	}
	count := 0
	switch message := message.(type) {
	case *traces.ExportTraceServiceRequest:
		for _, resource := range message.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				count += len(scope.Spans)
			}
		}
	case *metrics.ExportMetricsServiceRequest:
		for _, resource := range message.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				count += len(scope.Metrics)
			}
		}
	case *logs.ExportLogsServiceRequest:
		for _, resource := range message.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				count += len(scope.LogRecords)
			}
		}
	}
	return count, nil
}

// Every token consumed by ID validation or by skipping an unknown value uses
// this shared budget. Combining the checks avoids a separate full JSON walk.
type boundedJSONDecoder struct {
	*json.Decoder
	remaining int
	depth     int
}

func (d *boundedJSONDecoder) Token() (json.Token, error) {
	token, err := d.Decoder.Token()
	if err != nil {
		return nil, err
	}
	d.remaining--
	if d.remaining < 0 {
		return nil, errPayloadComplexity
	}
	if delimiter, ok := token.(json.Delim); ok {
		switch delimiter {
		case '{', '[':
			d.depth++
		case '}', ']':
			d.depth--
		}
		if d.depth > maxPayloadDepth {
			return nil, errPayloadComplexity
		}
	}
	return token, nil
}

func checkProtoComplexity(body []byte, descriptor protoreflect.MessageDescriptor, depth int, budget *int) error {
	if depth > maxPayloadDepth {
		return errPayloadComplexity
	}
	for len(body) > 0 {
		*budget--
		if *budget < 0 {
			return errPayloadComplexity
		}
		number, kind, n := protowire.ConsumeTag(body)
		if n < 0 {
			return protowire.ParseError(n)
		}
		body = body[n:]
		// OTLP uses proto3 without groups. Reject unknown groups rather than
		// allowing an unbounded recursive skip in the generic decoder.
		if kind == protowire.StartGroupType || kind == protowire.EndGroupType {
			return errPayloadComplexity
		}
		if kind == protowire.BytesType {
			value, n := protowire.ConsumeBytes(body)
			if n < 0 {
				return protowire.ParseError(n)
			}
			if field := descriptor.Fields().ByNumber(protoreflect.FieldNumber(number)); field != nil {
				if field.Kind() == protoreflect.MessageKind {
					if err := checkProtoComplexity(value, field.Message(), depth+1, budget); err != nil {
						return err
					}
				} else if field.Cardinality() == protoreflect.Repeated && field.Kind() != protoreflect.StringKind && field.Kind() != protoreflect.BytesKind {
					for len(value) > 0 {
						*budget--
						if *budget < 0 {
							return errPayloadComplexity
						}
						var size int
						switch field.Kind() {
						case protoreflect.DoubleKind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
							_, size = protowire.ConsumeFixed64(value)
						case protoreflect.FloatKind, protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind:
							_, size = protowire.ConsumeFixed32(value)
						default:
							_, size = protowire.ConsumeVarint(value)
						}
						if size < 0 {
							return protowire.ParseError(size)
						}
						value = value[size:]
					}
				}
			}
			body = body[n:]
			continue
		}
		n = protowire.ConsumeFieldValue(number, kind, body)
		if n < 0 {
			return protowire.ParseError(n)
		}
		body = body[n:]
	}
	return nil
}

func checkJSONIDs(decoder *boundedJSONDecoder, descriptor protoreflect.MessageDescriptor) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return nil
	}
	if token != json.Delim('{') {
		return errors.New("OTLP message must be a JSON object")
	}
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return err
		}
		name, ok := token.(string)
		if !ok {
			return errors.New("invalid OTLP JSON field")
		}
		field := descriptor.Fields().ByJSONName(name)
		if field == nil {
			field = descriptor.Fields().ByName(protoreflect.Name(name))
		}
		if field != nil && field.Kind() == protoreflect.MessageKind {
			if field.IsList() {
				token, err = decoder.Token()
				if err != nil {
					return err
				}
				if token == nil {
					continue
				}
				if token != json.Delim('[') {
					return errors.New("OTLP repeated message must be an array")
				}
				for decoder.More() {
					if err = checkJSONIDs(decoder, field.Message()); err != nil {
						return err
					}
				}
				if _, err = decoder.Token(); err != nil {
					return err
				}
			} else if err = checkJSONIDs(decoder, field.Message()); err != nil {
				return err
			}
		} else if field != nil && field.Kind() == protoreflect.BytesKind && (field.Name() == "trace_id" || field.Name() == "span_id" || field.Name() == "parent_span_id") {
			token, err = decoder.Token()
			if err != nil {
				return err
			}
			if token == nil {
				continue
			}
			value, ok := token.(string)
			if !ok {
				return errors.New("OTLP identifier must be a hex string")
			}
			if value == "" {
				continue
			}
			expected := 16
			if field.Name() == "trace_id" {
				expected = 32
			}
			if len(value) != expected {
				return errors.New("invalid OTLP identifier length")
			}
			for index := 0; index < len(value); index++ {
				ch := value[index]
				if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F') {
					return errors.New("invalid OTLP identifier hex")
				}
			}
		} else if err = skipJSONValue(decoder); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func skipJSONValue(decoder *boundedJSONDecoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); ok && (delimiter == '{' || delimiter == '[') {
		for decoder.More() {
			if err = skipJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
	}
	return err
}

func (s *Server) reject(w http.ResponseWriter, req *http.Request, code int, message string) {
	s.mu.Lock()
	s.stats.Rejected++
	s.mu.Unlock()
	status := &statuspb.Status{Code: 3, Message: message}
	switch code {
	case http.StatusUnauthorized:
		status.Code = 16
	case http.StatusNotFound:
		status.Code = 5
	case http.StatusMethodNotAllowed:
		status.Code = 12
	case http.StatusRequestEntityTooLarge:
		status.Code = 8
	case http.StatusServiceUnavailable:
		status.Code = 14
	}
	contentType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	var body []byte
	if contentType == "application/x-protobuf" {
		body, _ = proto.Marshal(status)
	} else {
		contentType = "application/json"
		body, _ = protojson.Marshal(status)
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func (s *Server) finish(job exportJob, ok bool, rejected uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.QueueRequests--
	s.stats.QueueBytes -= int64(len(job.body))
	if ok {
		if job.consumer != "" {
			s.stats.Processed++
		} else {
			s.stats.Exported++
		}
	} else {
		s.stats.Failed++
		s.stats.Dropped++
	}
	s.stats.PartialRejected += rejected
}

func (s *Server) export(job exportJob) (bool, uint64) {
	if job.consumer != "" {
		ctx, cancel := context.WithTimeout(s.workerCtx, time.Duration(s.cfg.TimeoutMS)*time.Millisecond)
		defer cancel()
		return callProcessor(ctx, s.processors[job.consumer], job.signal, job.contentType, job.body) == nil, 0
	}
	for attempt := 0; attempt < s.cfg.MaxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(s.workerCtx, http.MethodPost, s.cfg.SignalEndpoint(job.signal), bytes.NewReader(job.body))
		if err != nil {
			return false, 0
		}
		for key, value := range s.cfg.Headers {
			req.Header.Set(key, value)
		}
		req.Header.Set("Content-Type", job.contentType)
		response, err := s.client.Do(req)
		retry, delay := err != nil, time.Duration(100*(1<<attempt))*time.Millisecond
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10+1))
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				if readErr != nil || len(body) > 64<<10 {
					return false, 0
				}
				rejected, err := rejectedItems(job.signal, response.Header.Get("Content-Type"), job.contentType, body)
				return err == nil, rejected
			}
			switch response.StatusCode {
			case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				retry = true
			}
			if seconds, e := strconv.Atoi(response.Header.Get("Retry-After")); e == nil && seconds > 0 {
				// A longer server delay exceeds our short retry budget. Drop
				// instead of violating Retry-After by retrying prematurely.
				if seconds > 1 {
					retry = false
				} else {
					delay = time.Second
				}
			} else if date, e := http.ParseTime(response.Header.Get("Retry-After")); e == nil && time.Until(date) > delay {
				wait := time.Until(date)
				if wait > time.Second {
					retry = false
				} else {
					delay = wait
				}
			}
		}
		if !retry || attempt+1 == s.cfg.MaxAttempts || s.workerCtx.Err() != nil {
			return false, 0
		}
		s.mu.Lock()
		s.stats.Retried++
		s.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-s.workerCtx.Done():
			timer.Stop()
			return false, 0
		case <-timer.C:
		}
	}
	return false, 0
}

func rejectedItems(signal, contentType, fallback string, body []byte) (uint64, error) {
	if len(body) == 0 {
		return 0, nil
	}
	var message proto.Message
	switch signal {
	case "traces":
		message = &traces.ExportTraceServiceResponse{}
	case "metrics":
		message = &metrics.ExportMetricsServiceResponse{}
	case "logs":
		message = &logs.ExportLogsServiceResponse{}
	}
	if contentType == "" {
		contentType = fallback
	}
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return 0, err
	}
	if media == "application/json" {
		err = (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, message)
	} else if media == "application/x-protobuf" {
		err = proto.Unmarshal(body, message)
	} else {
		return 0, errors.New("invalid OTLP response content type")
	}
	if err != nil {
		return 0, err
	}
	var rejected int64
	switch message := message.(type) {
	case *traces.ExportTraceServiceResponse:
		rejected = message.GetPartialSuccess().GetRejectedSpans()
	case *metrics.ExportMetricsServiceResponse:
		rejected = message.GetPartialSuccess().GetRejectedDataPoints()
	case *logs.ExportLogsServiceResponse:
		rejected = message.GetPartialSuccess().GetRejectedLogRecords()
	}
	if rejected < 0 {
		return 0, errors.New("invalid negative rejection count")
	}
	return uint64(rejected), nil
}

// Serve binds exactly the configured address. It never retries a bind failure
// on another port. Its process manager is responsible for restarting failures.
func (s *Server) Serve(ctx context.Context) error {
	s.mu.Lock()
	if s.served || !s.accepting {
		s.mu.Unlock()
		return errors.New("receiver server cannot be served twice or after closing")
	}
	s.served = true
	s.mu.Unlock()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Close(shutdown)
	}()
	listener, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return &ListenAddressError{Address: s.cfg.Listen, Err: err}
	}
	listener = &connectionLimitedListener{Listener: listener, slots: make(chan struct{}, s.cfg.MaxConnections), done: make(chan struct{})}
	if s.cfg.TLSCertFile != "" {
		certificate, err := tls.LoadX509KeyPair(s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
		if err != nil {
			_ = listener.Close()
			return errors.New("cannot load receiver TLS certificate and key")
		}
		listener = tls.NewListener(listener, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}})
	}
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	s.mu.Lock()
	s.httpServer = server
	closing := !s.accepting
	s.mu.Unlock()
	if closing {
		_ = listener.Close()
		return nil
	}
	serveDone := make(chan struct{})
	defer close(serveDone)
	go func() {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.Close(shutdown)
		case <-serveDone:
		}
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Close stops acceptance, then flushes accepted memory jobs within ctx's budget.
// Expiry cancels network attempts and drops remaining jobs without disk replay.
func (s *Server) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.accepting = false
		close(s.jobs)
		server := s.httpServer
		s.mu.Unlock()
		if server != nil {
			go func() {
				if server.Shutdown(ctx) != nil {
					_ = server.Close()
				}
			}()
		}
	})
	select {
	case <-s.done:
		s.cancel()
		s.closeProcessors(ctx)
		return nil
	case <-ctx.Done():
		s.cancel()
		s.closeProcessors(ctx)
		s.mu.Lock()
		server := s.httpServer
		s.mu.Unlock()
		if server != nil {
			_ = server.Close()
		}
		return ctx.Err()
	}
}

func (s *Server) closeProcessors(ctx context.Context) {
	s.processorClose.Do(func() {
		for _, p := range s.processors {
			closeProcessor(ctx, p)
		}
	})
}

type connectionLimitedListener struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}

func (l *connectionLimitedListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConnection{Conn: conn, release: func() { <-l.slots }}, nil
}
func (l *connectionLimitedListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitedConnection struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConnection) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }
