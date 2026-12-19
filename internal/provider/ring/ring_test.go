package ring

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/provider"
)

var _ provider.LiveProvider = (*Provider)(nil)

func TestToken(t *testing.T) {
	tok := Token{RefreshToken: "rt1", HardwareID: "hid"}
	got, err := ParseToken(tok.Encode())
	if err != nil || got != tok {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	// A bare refresh token gets a stable hardware id.
	a, _ := ParseToken("bare-token")
	b, _ := ParseToken("bare-token")
	if a.RefreshToken != "bare-token" || a.HardwareID == "" || a.HardwareID != b.HardwareID {
		t.Fatalf("bare: %+v %+v", a, b)
	}
	if _, err := ParseToken(" "); err == nil {
		t.Fatal("empty token accepted")
	}
}

func TestTokenFile(t *testing.T) {
	f := TokenFile{Path: filepath.Join(t.TempDir(), "ring-token.json")}
	env := Token{RefreshToken: "rt1", HardwareID: "hid"}.Encode()
	if got, _ := f.Load(env); got.RefreshToken != "rt1" {
		t.Fatalf("no file: %+v", got)
	}
	if err := f.Save(env, Token{RefreshToken: "rt2", HardwareID: "hid"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Load(env); got.RefreshToken != "rt2" || got.HardwareID != "hid" {
		t.Fatalf("saved token not used: %+v", got)
	}
	// A new sign-in in the environment wins over the saved token.
	fresh := Token{RefreshToken: "new", HardwareID: "hid2"}.Encode()
	if got, _ := f.Load(fresh); got.RefreshToken != "new" {
		t.Fatalf("new env token ignored: %+v", got)
	}
	if fi, err := os.Stat(f.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode: %v %v", fi, err)
	}
}

func TestLoginTwoFactor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["client_id"] != clientID || body["grant_type"] != "password" || r.Header.Get("hardware_id") != "hid" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if r.Header.Get("2fa-code") != "123456" {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"tsv_state":"sms","phone":"+32xxxxxx12"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"a","expires_in":3600,"refresh_token":"rt"}`))
	}))
	defer srv.Close()
	old := oauthURLForTest(srv.URL)
	defer old()

	_, err := Login(context.Background(), srv.Client(), "me@example.com", "pw", "", "hid")
	var tfa *TwoFactorError
	if !errors.As(err, &tfa) || !strings.Contains(tfa.Prompt, "sms") {
		t.Fatalf("want 2FA, got %v", err)
	}
	tok, err := Login(context.Background(), srv.Client(), "me@example.com", "pw", "123456", "hid")
	if err != nil || tok.RefreshToken != "rt" || tok.HardwareID != "hid" {
		t.Fatalf("login: %+v %v", tok, err)
	}
}

// oauthURLForTest points Login at a test server.
func oauthURLForTest(u string) func() {
	old := loginURL
	loginURL = u
	return func() { loginURL = old }
}

// fakeRing is Ring's cloud: OAuth, the REST APIs and the signalling
// websocket, with a Pion peer as the camera.
type fakeRing struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	refresh   string // the valid refresh token
	access    string
	sessions  int
	calls     []string
	expireOne bool // answer the next API call with 401
	camera    *webrtc.PeerConnection
	closed    []string
}

func newFakeRing(t *testing.T) *fakeRing {
	f := &fakeRing{t: t, refresh: "rt1"}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if body["refresh_token"] != f.refresh {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusUnauthorized)
			return
		}
		// Ring rotates the refresh token on every use.
		f.refresh += "+"
		f.access = "access-" + f.refresh
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": f.access, "expires_in": 3600, "refresh_token": f.refresh})
	})
	api := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.calls = append(f.calls, r.Method+" "+r.URL.Path)
			ok := r.Header.Get("Authorization") == "Bearer "+f.access && !f.expireOne
			f.expireOne = false
			f.mu.Unlock()
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("POST /clients_api/session", api(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.sessions++
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"profile":{"id":1}}`))
	}))
	mux.HandleFunc("GET /clients_api/ring_devices", api(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"doorbots":[{"id":101,"description":"Front Door","kind":"doorbell_v4","battery_life":"87"}],
			"authorized_doorbots":[{"id":102,"description":"Neighbour","kind":"lpd_v2","battery_life":null}],
			"stickup_cams":[{"id":103,"description":"Garden","kind":"stickup_cam_v3","battery_life":55},{"id":101,"description":"dup"}],
			"chimes":[{"id":200,"description":"Chime","kind":"chime"}]}`))
	}))
	mux.HandleFunc("GET /clients_api/video_search/history", api(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("doorbot_id") != "101" || q.Get("date_from") == "" || q.Get("date_to") == "" {
			http.Error(w, "bad query "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"video_search":[
			{"ding_id":"7001","created_at":1766145600000,"duration":12.5,"kind":"motion","state":"timed_out"},
			{"ding_id":7002,"created_at":1766145700000,"duration":30,"kind":"ding","state":"completed"},
			{"ding_id":"7003","created_at":1766145800000,"duration":60,"kind":"on_demand"}]}`))
	}))
	mux.HandleFunc("GET /clients_api/dings/{id}/recording", api(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"url": f.srv.URL + "/s3/" + r.PathValue("id") + ".mp4?sig=x"})
	}))
	mux.HandleFunc("GET /s3/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "S3 links carry their own signature", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte("mp4 of " + r.PathValue("name")))
	})
	mux.HandleFunc("POST /app/clap/ticket/request/signalsocket", api(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ticket":"tk1"}`))
	}))
	mux.HandleFunc("GET /ws", f.signal)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRing) client(onRefresh func(Token)) *Client {
	auth := NewAuth(Token{RefreshToken: "rt1", HardwareID: "hid"}, f.srv.Client(), onRefresh)
	auth.URL = f.srv.URL + "/oauth"
	return &Client{Auth: auth, HTTP: f.srv.Client(), ClientAPI: f.srv.URL + "/clients_api/", AppAPI: f.srv.URL + "/app/"}
}

// signal plays Ring's signalling: session_created, then the camera's
// answer and candidates; it records close messages.
func (f *fakeRing) signal(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("token") != "tk1" || r.URL.Query().Get("api_version") != "4.0" {
		http.Error(w, "bad ticket", http.StatusUnauthorized)
		return
	}
	up := websocket.Upgrader{}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	var wmu sync.Mutex
	write := func(method string, body map[string]any) {
		body["doorbot_id"] = 101
		body["session_id"] = "s1"
		wmu.Lock()
		defer wmu.Unlock()
		_ = ws.WriteJSON(map[string]any{"method": method, "body": body})
	}
	var pc *webrtc.PeerConnection
	for {
		var msg message
		if err := ws.ReadJSON(&msg); err != nil {
			return
		}
		switch msg.Method {
		case "live_view":
			if id, _ := msg.Body["doorbot_id"].(float64); id != 101 {
				f.t.Errorf("live_view for %v", msg.Body["doorbot_id"])
			}
			// Another camera's message on the same socket is ignored.
			wmu.Lock()
			_ = ws.WriteJSON(map[string]any{"method": "sdp", "body": map[string]any{"doorbot_id": 999, "sdp": "garbage"}})
			wmu.Unlock()
			write("session_created", map[string]any{})
			pc = f.answer(msg.Body["sdp"].(string), write)
		case "ice":
			if pc != nil {
				_ = pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: msg.Body["ice"].(string)})
			}
		case "close":
			f.mu.Lock()
			f.closed = append(f.closed, msg.Body["session_id"].(string))
			f.mu.Unlock()
		}
	}
}

func (f *fakeRing) answer(offer string, write func(string, map[string]any)) *webrtc.PeerConnection {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		f.t.Error(err)
		return nil
	}
	track, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "ring")
	if _, err := pc.AddTrack(track); err != nil {
		f.t.Error(err)
	}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			write("ice", map[string]any{"ice": c.ToJSON().Candidate, "mlineindex": 0})
		}
	})
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		f.t.Error(err)
		return pc
	}
	answer, _ := pc.CreateAnswer(nil)
	_ = pc.SetLocalDescription(answer)
	write("sdp", map[string]any{"sdp": answer.SDP, "type": "answer"})
	go func() {
		// Keyframe-ish H.264 (IDR NAL) a few times a second.
		frame := []byte{0, 0, 0, 1, 0x65, 0x88, 0x84, 0x00, 0x33}
		for i := 0; i < 200; i++ {
			if pc.ConnectionState() == webrtc.PeerConnectionStateClosed {
				return
			}
			_ = track.WriteSample(media.Sample{Data: frame, Duration: 40 * time.Millisecond})
			time.Sleep(40 * time.Millisecond)
		}
	}()
	f.mu.Lock()
	f.camera = pc
	f.mu.Unlock()
	return pc
}

func TestProviderCamerasEventsDownload(t *testing.T) {
	f := newFakeRing(t)
	var saved []Token
	p := &Provider{Client: f.client(func(tok Token) { saved = append(saved, tok) })}
	ctx := context.Background()

	cams, err := p.Cameras(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cams) != 3 || cams[0] != (provider.Camera{ID: "101", Name: "Front Door", Model: "doorbell_v4", Battery: true}) ||
		cams[1].Battery || cams[1].ID != "102" || !cams[2].Battery {
		t.Fatalf("cameras: %+v", cams)
	}
	if len(saved) != 1 || saved[0].RefreshToken != "rt1+" || saved[0].HardwareID != "hid" {
		t.Fatalf("rotated token not saved: %+v", saved)
	}

	now := time.UnixMilli(1766146000000)
	events, err := p.Events(ctx, "101", now.Add(-3*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].ID != "7001" || events[0].Duration != 12500*time.Millisecond ||
		!events[0].Start.Equal(time.UnixMilli(1766145600000)) || events[1].ID != "7002" || events[1].Attrs["kind"] != "ding" {
		t.Fatalf("events (live views left out): %+v", events)
	}

	// An expired access token is renewed once, with a new session.
	f.mu.Lock()
	f.expireOne = true
	f.mu.Unlock()
	dst := filepath.Join(t.TempDir(), "clip.mp4")
	n, err := p.Download(ctx, "101", events[1], events[1].End(), dst)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dst)
	if string(b) != "mp4 of 7002.mp4" || n != int64(len(b)) {
		t.Fatalf("download: %q (%d)", b, n)
	}
	f.mu.Lock()
	sessions := f.sessions
	f.mu.Unlock()
	if sessions != 2 || len(saved) != 2 {
		t.Fatalf("after a 401: %d sessions, %d token refreshes", sessions, len(saved))
	}

	if _, err := p.Events(ctx, "abc", now, now); err == nil {
		t.Fatal("non-numeric id accepted")
	}
}

func TestRefreshFailureKeepsToken(t *testing.T) {
	f := newFakeRing(t)
	c := f.client(nil)
	f.mu.Lock()
	f.refresh = "something-else"
	f.mu.Unlock()
	if _, err := c.Devices(context.Background()); err == nil {
		t.Fatal("expected an auth error")
	}
	c.Auth.mu.Lock()
	kept := c.Auth.token.RefreshToken
	c.Auth.mu.Unlock()
	if kept != "rt1" {
		t.Fatalf("refresh token lost after a failure: %q", kept)
	}
}

func TestLiveStream(t *testing.T) {
	f := newFakeRing(t)
	p := &Provider{Client: f.client(nil), SignalURL: "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws"}
	opener, err := p.LiveStream(context.Background(), provider.Camera{ID: "101", Battery: true})
	if err != nil {
		t.Fatal(err)
	}
	video := make(chan struct{}, 1)
	onTrack := func(tr live.Track) {
		if tr.Kind != "video" || !strings.EqualFold(tr.Codec, webrtc.MimeTypeH264) {
			return
		}
		go func() {
			if _, _, err := tr.Track.ReadRTP(); err == nil {
				video <- struct{}{}
			}
			_, _ = io.Copy(io.Discard, readerOf(tr.Track))
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	up, err := opener.Open(ctx, onTrack, slog.New(slog.DiscardHandler), live.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !up.NoExtend() {
		t.Error("battery camera not reported")
	}
	if err := up.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-video:
	case <-ctx.Done():
		t.Fatal("no video from the camera")
	}
	up.RequestKeyframe()
	up.Close()
	select {
	case <-up.Done():
	default:
		t.Fatal("Done not closed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		closed := append([]string(nil), f.closed...)
		f.mu.Unlock()
		if len(closed) == 1 && closed[0] == "s1" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("Ring was not told the live view ended")
}

func TestCloseError(t *testing.T) {
	body := map[string]any{"reason": map[string]any{"code": 6.0, "text": "timeout"}}
	if err := closeError(body, true); !errors.Is(err, live.ErrStreamLimit) {
		t.Fatalf("battery close: %v", err)
	}
	if err := closeError(body, false); errors.Is(err, live.ErrStreamLimit) || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("wired close: %v", err)
	}
}

// readerOf drains a remote track.
type trackReader struct{ t *webrtc.TrackRemote }

func readerOf(t *webrtc.TrackRemote) io.Reader { return trackReader{t} }

func (r trackReader) Read(p []byte) (int, error) {
	n, _, err := r.t.Read(p)
	return n, err
}
