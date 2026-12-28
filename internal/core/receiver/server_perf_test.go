package receiver

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func TestSmallSustainedFlowReleasesPayloadReservations(t *testing.T) {
	var exported atomic.Uint64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		exported.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL, Workers: 2})
	fixtures := signalFixtures()
	const requests = 60
	for n := 0; n < requests; n++ {
		signal := []string{"traces", "metrics", "logs"}[n%3]
		body, err := marshalFixtureJSON(fixtures[signal])
		if err != nil {
			t.Fatal(err)
		}
		if response := submit(t, s, signal, "application/json", body, nil); response.Code != 200 {
			t.Fatalf("sustained ingestion: %d", response.Code)
		}
		time.Sleep(time.Millisecond)
	}
	stats := waitStats(t, s, func(v Stats) bool { return v.Exported == requests && v.QueueRequests == 0 })
	if exported.Load() != requests || stats.QueueBytes != 0 || stats.Failed != 0 || stats.Dropped != 0 {
		t.Fatalf("sustained flow retained requests or lost exports: %+v", stats)
	}
}

type heldValidationBody struct {
	*bytes.Reader
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func (b *heldValidationBody) Read(p []byte) (int, error) {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.release
	return b.Reader.Read(p)
}
func (b *heldValidationBody) Close() error { b.unblock(); return nil }
func (b *heldValidationBody) unblock()     { b.releaseOnce.Do(func() { close(b.release) }) }

type observedBody struct {
	*bytes.Reader
	reads atomic.Uint32
}

func (b *observedBody) Read(p []byte) (int, error) { b.reads.Add(1); return b.Reader.Read(p) }
func (b *observedBody) Close() error               { return nil }

func TestBusyValidatorRejectsBurstBeforeReadingBodies(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	s := testReceiver(t, Config{Endpoint: backend.URL, Workers: 1, MaxRequestBytes: 4096, MaxQueueBytes: 8192})
	body, _ := marshalFixtureJSON(signalFixtures()["logs"])
	held := &heldValidationBody{Reader: bytes.NewReader(body), entered: make(chan struct{}), release: make(chan struct{})}
	defer held.unblock()
	first := httptest.NewRequest(http.MethodPost, "/v1/logs", held)
	first.Header.Set("Content-Type", "application/json")
	firstResponse := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() { s.Handler().ServeHTTP(firstResponse, first); close(firstDone) }()
	select {
	case <-held.entered:
	case <-time.After(time.Second):
		t.Fatal("slow producer did not acquire validation slot")
	}
	// Every burst request is rejected without reading its body or reserving
	// queue payload capacity. Producers retain responsibility for retry policy.
	for n := 0; n < 12; n++ {
		observed := &observedBody{Reader: bytes.NewReader(body)}
		req := httptest.NewRequest(http.MethodPost, "/v1/logs", observed)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { s.Handler().ServeHTTP(response, req); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			held.unblock()
			<-done
			t.Fatal("overloaded validation parked a request")
		}
		if response.Code != 503 || response.Header().Get("Retry-After") != "1" || observed.reads.Load() != 0 {
			t.Fatalf("overloaded validation consumed producer body: status=%d reads=%d", response.Code, observed.reads.Load())
		}
	}
	if stats := s.Stats(); stats.QueueRequests != 1 || stats.QueueBytes != 4096 || stats.Rejected != 12 {
		t.Fatalf("burst bypassed resource accounting: %+v", stats)
	}
	held.unblock()
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("initial producer did not finish")
	}
	if firstResponse.Code != 200 {
		t.Fatal(firstResponse.Code)
	}
	waitStats(t, s, func(v Stats) bool { return v.Exported == 1 && v.QueueRequests == 0 && v.QueueBytes == 0 })
}

func TestUnknownJSONValuesShareDepthAndTokenBudgets(t *testing.T) {
	base, _ := marshalFixtureJSON(signalFixtures()["logs"])
	prefix := strings.TrimSuffix(string(base), "}") + `,"unknown":`
	for _, tc := range []struct{ name, value string }{
		{"depth", strings.Repeat("[", maxPayloadDepth) + "0" + strings.Repeat("]", maxPayloadDepth)},
		{"tokens", "[" + strings.Repeat("0,", maxPayloadFields) + "0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validatePayload("logs", "application/json", []byte(prefix+tc.value+"}"))
			if !errors.Is(err, errPayloadComplexity) {
				t.Fatalf("unknown field escaped the shared %s limit: %v", tc.name, err)
			}
		})
	}
	// An unknown field is opaque to schema validation, even if it contains a
	// property named traceId. It is still traversed for structural limits.
	count, err := validatePayload("logs", "application/json", []byte(prefix+`{"traceId":"an-application-string","items":[1,2,3]}}`))
	if err != nil || count != 1 {
		t.Fatalf("valid unknown fields rejected: count=%d error=%v", count, err)
	}
}

func TestJSONStillUsesOfficialKnownFieldValidation(t *testing.T) {
	body, _ := marshalFixtureJSON(signalFixtures()["traces"])
	bad := bytes.Replace(body, []byte(`"9007199254740993"`), []byte(`"invalid-integer"`), 1)
	if bytes.Equal(body, bad) {
		t.Fatal("invalid field fixture was not changed")
	}
	if _, err := validatePayload("traces", "application/json", bad); err == nil {
		t.Fatal("known integer field bypassed official validation")
	}
	if _, err := validatePayload("traces", "application/json", append(body, []byte(`{}`)...)); err == nil {
		t.Fatal("trailing JSON accepted")
	}
}

func BenchmarkValidateSmallSignals(b *testing.B) {
	fixtures := signalFixtures()
	for _, signal := range []string{"traces", "metrics", "logs"} {
		for _, media := range []string{"application/json", "application/x-protobuf"} {
			var body []byte
			if media == "application/json" {
				body, _ = marshalFixtureJSON(fixtures[signal])
			} else {
				body, _ = proto.Marshal(fixtures[signal])
			}
			b.Run(signal+"/"+media, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for n := 0; n < b.N; n++ {
					if count, err := validatePayload(signal, media, body); err != nil || count != 1 {
						b.Fatalf("small signal: count=%d error=%v", count, err)
					}
				}
			})
		}
	}
}
