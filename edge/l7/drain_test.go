package l7

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/backend"
)

// drainRig is a TLS HTTP/2 gateway in front of one fake backend whose tokens
// are 20 ms apart, plus a client that counts its dials.
type drainRig struct {
	gw     *Gateway
	srv    *httptest.Server
	client *http.Client
	dials  atomic.Int32
}

func newDrainRig(t *testing.T) *drainRig {
	t.Helper()
	b := &backend.Server{Name: "b1"}
	b.SetBehaviour(0, 20*time.Millisecond, 0)
	u := h2cBackend(t, "b1", b)
	p, _ := NewPolicy("p2c", rnd())
	r := &drainRig{gw: &Gateway{Pool: &Pool{Policy: p, Backends: []*Backend{{Name: "b1", URL: u}}}, Transport: NewTransport()}}
	r.srv = httptest.NewUnstartedServer(r.gw)
	r.srv.EnableHTTP2 = true
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	tr := r.srv.Client().Transport.(*http.Transport).Clone()
	d := &net.Dialer{}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		r.dials.Add(1)
		return d.DialContext(ctx, network, addr)
	}
	r.client = &http.Client{Transport: tr}
	return r
}

// stream starts a streamed request of n tokens and returns once the first
// event arrived; the channel reports whether message_stop was read.
func (r *drainRig) stream(t *testing.T, n int) <-chan bool {
	t.Helper()
	body := `{"max_tokens":` + strconv.Itoa(n) + `,"stream":true,"messages":[]}`
	resp, err := r.client.Post(r.srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("proto %s", resp.Proto)
	}
	br := bufio.NewReader(resp.Body)
	br.ReadString('\n')
	done := make(chan bool, 1)
	go func() {
		defer resp.Body.Close()
		stop := false
		for {
			line, err := br.ReadString('\n')
			stop = stop || strings.TrimSpace(line) == "event: message_stop"
			if err != nil {
				done <- stop
				return
			}
		}
	}()
	return done
}

func TestDrainLetsStreamsFinish(t *testing.T) {
	r := newDrainRig(t)
	done := r.stream(t, 15) // ~300 ms
	d := &Drainer{Server: r.srv.Config, Gateway: r.gw, Delay: 50 * time.Millisecond, Window: 2 * time.Second}
	cut, err := d.Drain(context.Background())
	if err != nil || cut != 0 {
		t.Fatalf("drain: cut=%d err=%v", cut, err)
	}
	if !<-done {
		t.Fatal("stream did not finish with message_stop")
	}
	if !d.Draining() {
		t.Fatal("Draining() false after Drain")
	}
}

func TestDrainHealthTurns503(t *testing.T) {
	r := newDrainRig(t)
	d := &Drainer{Server: r.srv.Config, Gateway: r.gw, Delay: 300 * time.Millisecond, Window: time.Second}
	rec := httptest.NewRecorder()
	d.Healthz(rec, nil)
	if rec.Code != 200 {
		t.Fatalf("healthz before drain: %d", rec.Code)
	}
	go d.Drain(context.Background())
	time.Sleep(50 * time.Millisecond)
	rec = httptest.NewRecorder()
	d.Healthz(rec, nil)
	if rec.Code != 503 {
		t.Fatalf("healthz while draining: %d", rec.Code)
	}
	resp, err := r.client.Get(r.srv.URL + "/v1/models")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("new request during the drain delay: %v %v", err, resp)
	}
	resp.Body.Close()
}

func TestDrainSendsGOAWAY(t *testing.T) {
	r := newDrainRig(t)
	done := r.stream(t, 25) // ~500 ms on the one connection
	if r.dials.Load() != 1 {
		t.Fatalf("dials %d", r.dials.Load())
	}
	d := &Drainer{Server: r.srv.Config, Gateway: r.gw, Window: 2 * time.Second}
	go d.Drain(context.Background())
	time.Sleep(100 * time.Millisecond)
	// After GOAWAY the client must not put a new stream on the old connection;
	// it dials again (and here the listener is closed, so the request fails).
	if resp, err := r.client.Get(r.srv.URL + "/v1/models"); err == nil {
		resp.Body.Close()
		t.Fatal("new request succeeded on a draining server")
	}
	if r.dials.Load() != 2 {
		t.Fatalf("dials %d, want a second dial after GOAWAY", r.dials.Load())
	}
	if !<-done {
		t.Fatal("in-flight stream did not finish")
	}
}

func TestDrainCutsAtWindow(t *testing.T) {
	r := newDrainRig(t)
	done := r.stream(t, 250) // ~5 s
	d := &Drainer{Server: r.srv.Config, Gateway: r.gw, Window: 200 * time.Millisecond}
	cut, err := d.Drain(context.Background())
	if err != nil || cut != 1 {
		t.Fatalf("drain: cut=%d err=%v, want 1", cut, err)
	}
	if <-done {
		t.Fatal("cut stream reported message_stop")
	}
}
