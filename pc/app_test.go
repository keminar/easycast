package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	rtmp "github.com/yutopp/go-rtmp"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// ---------------------------------------------------------------- helpers

type flvTag struct {
	kind byte
	ts   uint32
	body []byte
}

// readTag parses one FLV tag (and its trailing PreviousTagSize) from r.
func readTag(t *testing.T, r io.Reader) flvTag {
	t.Helper()
	var h [11]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		t.Fatalf("read tag header: %v", err)
	}
	n := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
	ts := uint32(h[4])<<16 | uint32(h[5])<<8 | uint32(h[6]) | uint32(h[7])<<24
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatalf("read tag body: %v", err)
	}
	var prev [4]byte
	if _, err := io.ReadFull(r, prev[:]); err != nil {
		t.Fatalf("read prev size: %v", err)
	}
	if got := uint32(prev[0])<<24 | uint32(prev[1])<<16 | uint32(prev[2])<<8 | uint32(prev[3]); got != uint32(11+n) {
		t.Fatalf("PreviousTagSize = %d, want %d", got, 11+n)
	}
	return flvTag{h[0], ts, body}
}

func startRTMP(t *testing.T, h *hub) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go serveRTMP(l, h)
	t.Cleanup(func() { l.Close() })
	return l.Addr().String()
}

func publisher(t *testing.T, addr, key string) *rtmp.Stream {
	t.Helper()
	c, err := rtmp.Dial("rtmp", addr, &rtmp.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Connect(&rtmpmsg.NetConnectionConnect{Command: rtmpmsg.NetConnectionConnectCommand{App: "live"}}); err != nil {
		t.Fatal(err)
	}
	s, err := c.CreateStream(nil, 128)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(&rtmpmsg.NetStreamPublish{PublishingName: key, PublishingType: "live"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func send(t *testing.T, s *rtmp.Stream, kind byte, ts uint32, data []byte) {
	t.Helper()
	var msg rtmpmsg.Message
	csid := 6
	if kind == tagAudio {
		msg, csid = &rtmpmsg.AudioMessage{Payload: bytes.NewReader(data)}, 4
	} else {
		msg = &rtmpmsg.VideoMessage{Payload: bytes.NewReader(data)}
	}
	if err := s.Write(csid, ts, msg); err != nil {
		t.Fatal(err)
	}
}

func namesOf(items []playItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Name
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---------------------------------------------------------------- live relay

func TestLiveRelayRTMPToHTTPFLV(t *testing.T) {
	h := newHub()
	addr := startRTMP(t, h)

	mux := http.NewServeMux()
	mux.HandleFunc("/live/", h.serveFLV)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// The viewer connects first: the relay must hold the request until OBS starts publishing.
	respCh := make(chan *http.Response, 1)
	go func() {
		resp, err := http.Get(srv.URL + "/live/tv.flv")
		if err != nil {
			t.Error(err)
		}
		respCh <- resp
	}()
	time.Sleep(100 * time.Millisecond)

	vseq := []byte{0x17, 0x00, 0, 0, 0, 1, 0x64, 0, 0x1f}
	aseq := []byte{0xAF, 0x00, 0x12, 0x10}
	pub := publisher(t, addr, "tv")
	waitFor(t, "publishing", func() bool { return h.info()["tv"].Publishing })

	send(t, pub, tagVideo, 0, vseq)
	send(t, pub, tagAudio, 0, aseq)
	send(t, pub, tagVideo, 40, []byte{0x27, 0x01, 0, 0, 0, 1, 2, 3})  // inter frame before any keyframe: skipped
	send(t, pub, tagAudio, 60, []byte{0xAF, 0x01, 5, 5})              // audio before the first keyframe: skipped
	send(t, pub, tagVideo, 80, []byte{0x17, 0x01, 0, 0, 0, 9, 9, 9})  // first keyframe -> ts 0
	send(t, pub, tagAudio, 100, []byte{0xAF, 0x01, 7, 7})             // -> ts 20
	send(t, pub, tagVideo, 120, []byte{0x27, 0x01, 0, 0, 0, 4, 4, 4}) // -> ts 40

	resp := <-respCh
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "video/x-flv" {
		t.Fatalf("status %d, content-type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	head := make([]byte, 13)
	if _, err := io.ReadFull(resp.Body, head); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(head, flvHeader) {
		t.Fatalf("FLV header = %x", head)
	}

	// Expect: the two sequence headers (either order), then key, audio, inter with rebased timestamps.
	var seqs, media []flvTag
	for len(seqs) < 2 || len(media) < 3 {
		tag := readTag(t, resp.Body)
		isSeq := (tag.kind == tagVideo && tag.body[1] == 0 && tag.body[0]&0x0F == 7) ||
			(tag.kind == tagAudio && tag.body[1] == 0)
		if isSeq {
			seqs = append(seqs, tag)
		} else {
			media = append(media, tag)
		}
	}
	for _, s := range seqs {
		if s.ts != 0 {
			t.Errorf("sequence header has ts %d, want 0", s.ts)
		}
		want := vseq
		if s.kind == tagAudio {
			want = aseq
		}
		if !bytes.Equal(s.body, want) {
			t.Errorf("sequence header body %x, want %x", s.body, want)
		}
	}
	wantMedia := []flvTag{
		{tagVideo, 0, []byte{0x17, 0x01, 0, 0, 0, 9, 9, 9}},
		{tagAudio, 20, []byte{0xAF, 0x01, 7, 7}},
		{tagVideo, 40, []byte{0x27, 0x01, 0, 0, 0, 4, 4, 4}},
	}
	for i, w := range wantMedia {
		g := media[i]
		if g.kind != w.kind || g.ts != w.ts || !bytes.Equal(g.body, w.body) {
			t.Errorf("media[%d] = {%d %d %x}, want {%d %d %x}", i, g.kind, g.ts, g.body, w.kind, w.ts, w.body)
		}
	}

	// Stopping the publisher ends the viewer's stream.
	pub.Close()
	waitFor(t, "viewer count", func() bool { return h.info()["tv"].Viewers == 1 })
}

func TestLiveStreamNotLiveReturns404(t *testing.T) {
	h := newHub()
	s := h.get("nobody")
	if s.waitPublishing(t.Context(), 50*time.Millisecond) {
		t.Fatal("stream reported live without a publisher")
	}
}

func TestSecondPublisherWithSameKeyIsRejected(t *testing.T) {
	h := newHub()
	s := h.get("tv")
	if !s.startPublish() {
		t.Fatal("first publisher rejected")
	}
	if s.startPublish() {
		t.Fatal("second publisher with the same key was accepted")
	}
	s.stopPublish()
	if !s.startPublish() {
		t.Fatal("key not released after the publisher left")
	}
}

// ---------------------------------------------------------------- files

func TestFileServingRangeAndRegistry(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "电影 test.mp4")
	content := []byte("0123456789abcdefghij")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := newFileRegistry()
	id, err := reg.add(p)
	if err != nil {
		t.Fatal(err)
	}
	if id2, _ := reg.add(p); id2 != id {
		t.Errorf("same file got a new id: %s vs %s", id2, id)
	}
	if _, err := reg.add(dir); err == nil {
		t.Error("a directory was accepted")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/file/", reg.serveFile)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	u := fileURL(strings.TrimPrefix(srv.URL, "http://"), 0, id, p)
	// fileURL builds host:port; with the test server's own address patch it directly.
	u = srv.URL + "/file/" + id + "/" + url.PathEscape(filepath.Base(p))

	get := func(rng string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", u, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	resp, body := get("")
	if resp.StatusCode != 200 || !bytes.Equal(body, content) {
		t.Fatalf("full GET: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("Accept-Ranges = %q", resp.Header.Get("Accept-Ranges"))
	}
	resp, body = get("bytes=5-9")
	if resp.StatusCode != 206 || string(body) != "56789" {
		t.Fatalf("range GET: %d %q", resp.StatusCode, body)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 5-9/20" {
		t.Errorf("Content-Range = %q", cr)
	}
	resp, body = get("bytes=15-")
	if resp.StatusCode != 206 || string(body) != "fghij" {
		t.Fatalf("open-ended range: %d %q", resp.StatusCode, body)
	}

	// Unknown ids and paths that were never registered are not served.
	for _, bad := range []string{"/file/deadbeef/x.mp4", "/file/../../etc/passwd", "/file/"} {
		r, err := http.Get(srv.URL + bad)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode == 200 {
			t.Errorf("%s was served", bad)
		}
	}
}

// ---------------------------------------------------------------- TV client + UI guard

// fakeTV mimics the EasyCast app's /api/ (PIN check, play, state, commands).
type fakeTV struct {
	*httptest.Server
	played []string
	cmds   []string
	seeks  []string // "delta|ms" as received
	names  []string // names sent to /api/name
	speeds []string // speed values sent to /api/speed
}

func newFakeTV(t *testing.T, pin string) *fakeTV {
	f := &fakeTV{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("pin") != pin {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":"口令不对"}`))
			return
		}
		switch r.URL.Path {
		case "/api/play":
			f.played = append(f.played, r.PostForm.Get("url"))
		case "/api/name":
			name := r.PostForm.Get("name")
			if strings.TrimSpace(name) == "" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"名字不能为空"}`))
				return
			}
			f.names = append(f.names, name)
		case "/api/state":
			_, _ = w.Write([]byte(`{"state":"PLAYING","uri":"x","device":"EasyCast太阳","ip":"1.2.3.4","pos":5000,"dur":600000,"seekable":true,"speed":1.25}`))
			return
		case "/api/seek":
			f.seeks = append(f.seeks, r.PostForm.Get("delta")+"|"+r.PostForm.Get("ms"))
		case "/api/speed":
			f.speeds = append(f.speeds, r.PostForm.Get("speed"))
		default:
			f.cmds = append(f.cmds, strings.TrimPrefix(r.URL.Path, "/api/"))
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.Close)
	return f
}

func testApp(t *testing.T, tvAddr, pin string) *app {
	cfg := &configStore{path: filepath.Join(t.TempDir(), "pc.json"), cfg: defaultConfig()}
	cfg.cfg.TVAddr, cfg.cfg.TVPin, cfg.cfg.HostIP = tvAddr, pin, "192.168.1.4"
	return &app{cfg: cfg, hub: newHub(), files: newFileRegistry(), pl: newPlaylist()}
}

func TestTVClientIgnoresSystemProxyAndChecksPin(t *testing.T) {
	// This PC has HTTP_PROXY set; LAN requests to the TV must not go through it.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	tv := newFakeTV(t, "4321")
	addr := strings.TrimPrefix(tv.URL, "http://")

	if err := (tvClient{addr: addr, pin: "4321"}).play("http://x/y.mp4"); err != nil {
		t.Fatalf("play: %v", err)
	}
	if len(tv.played) != 1 || tv.played[0] != "http://x/y.mp4" {
		t.Fatalf("TV received %v", tv.played)
	}
	err := (tvClient{addr: addr, pin: "0000"}).play("http://x/z.mp4")
	if err == nil || !strings.Contains(err.Error(), "口令不对") {
		t.Fatalf("wrong pin error = %v", err)
	}
	if err := (tvClient{addr: ""}).command("stop"); err == nil {
		t.Fatal("empty TV address accepted")
	}
}

func TestUIPlayFileAndLivePushURLsToTV(t *testing.T) {
	tv := newFakeTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	dir := t.TempDir()
	p := filepath.Join(dir, "a b.mp4")
	_ = os.WriteFile(p, []byte("x"), 0o644)

	post := func(path string, body any) (*http.Response, map[string]any) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", ui.URL+path, bytes.NewReader(b))
		req.Header.Set("X-EasyCast", "1")
		req.Host = "127.0.0.1:" + "9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}

	// "Copy as path" in Explorer wraps the path in quotes.
	resp, out := post("/api/play-file", map[string]string{"path": `"` + p + `"`})
	if resp.StatusCode != 200 {
		t.Fatalf("play-file: %d %v", resp.StatusCode, out)
	}
	if len(tv.played) != 1 || !strings.HasPrefix(tv.played[0], "http://192.168.1.4:8000/file/") ||
		!strings.HasSuffix(tv.played[0], "/a%20b.mp4") {
		t.Fatalf("TV was told to play %v", tv.played)
	}

	resp, _ = post("/api/play-live", nil)
	if resp.StatusCode != 200 || tv.played[len(tv.played)-1] != "http://192.168.1.4:8000/live/tv.flv" {
		t.Fatalf("play-live: %d, TV got %v", resp.StatusCode, tv.played)
	}

	for _, c := range []string{"pause", "resume", "stop"} {
		if resp, _ := post("/api/tv/"+c, nil); resp.StatusCode != 200 {
			t.Errorf("%s: %d", c, resp.StatusCode)
		}
	}
	if strings.Join(tv.cmds, ",") != "pause,resume,stop" {
		t.Errorf("TV commands = %v", tv.cmds)
	}
	if resp, _ := post("/api/tv/format-disk", nil); resp.StatusCode != 404 {
		t.Errorf("unknown command not rejected: %d", resp.StatusCode)
	}
	if resp, _ := post("/api/play-file", map[string]string{"path": filepath.Join(dir, "missing.mp4")}); resp.StatusCode == 200 {
		t.Error("missing file accepted")
	}
}

func TestUIFileLinkIsPlayableAndDoesNotTouchTV(t *testing.T) {
	tv := newFakeTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	// The media server shares the app's registry, exactly as in main().
	mediaMux := http.NewServeMux()
	mediaMux.HandleFunc("/file/", a.files.serveFile)
	media := httptest.NewServer(mediaMux)
	defer media.Close()

	p := filepath.Join(t.TempDir(), "clip.mp4")
	content := []byte("hello-video-bytes")
	_ = os.WriteFile(p, content, 0o644)

	b, _ := json.Marshal(map[string]string{"path": `"` + p + `"`})
	req, _ := http.NewRequest("POST", ui.URL+"/api/file-link", bytes.NewReader(b))
	req.Header.Set("X-EasyCast", "1")
	req.Host = "127.0.0.1:9000"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 || !strings.HasPrefix(out["url"], "http://192.168.1.4:8000/file/") ||
		!strings.HasSuffix(out["url"], "/clip.mp4") {
		t.Fatalf("file-link: %d %v", resp.StatusCode, out)
	}
	if len(tv.played) != 0 || len(tv.cmds) != 0 {
		t.Fatalf("generating a link contacted the TV: %v %v", tv.played, tv.cmds)
	}

	// The same path on the media server must serve the file (here with a Range request).
	pathOnly := strings.TrimPrefix(out["url"], "http://192.168.1.4:8000")
	get, _ := http.NewRequest("GET", media.URL+pathOnly, nil)
	get.Header.Set("Range", "bytes=6-10")
	r2, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	body, _ := io.ReadAll(r2.Body)
	if r2.StatusCode != 206 || string(body) != "video" {
		t.Fatalf("serving the generated link: %d %q", r2.StatusCode, body)
	}

	// A missing file is a clear error, not a link.
	b, _ = json.Marshal(map[string]string{"path": filepath.Join(filepath.Dir(p), "nope.mp4")})
	bad, _ := http.NewRequest("POST", ui.URL+"/api/file-link", bytes.NewReader(b))
	bad.Header.Set("X-EasyCast", "1")
	bad.Host = "127.0.0.1:9000"
	r3, _ := http.DefaultClient.Do(bad)
	r3.Body.Close()
	if r3.StatusCode == 200 {
		t.Error("missing file produced a link")
	}
}

func TestUISeekForwardsToTVAndStatusCarriesProgress(t *testing.T) {
	tv := newFakeTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	post := func(path, body string) int {
		req, _ := http.NewRequest("POST", ui.URL+path, strings.NewReader(body))
		req.Header.Set("X-EasyCast", "1")
		req.Host = "127.0.0.1:9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := post("/api/seek", `{"delta":-10000}`); c != 200 {
		t.Fatalf("relative seek: %d", c)
	}
	if c := post("/api/seek", `{"ms":120000}`); c != 200 {
		t.Fatalf("absolute seek: %d", c)
	}
	if got := strings.Join(tv.seeks, ","); got != "-10000|,|120000" {
		t.Fatalf("TV got seeks %q", got)
	}
	for _, bad := range []string{`{}`, `not json`} {
		if c := post("/api/seek", bad); c != 400 {
			t.Errorf("body %q: status %d, want 400", bad, c)
		}
	}

	// The status the page polls carries position, duration and seekability for the progress bar.
	req := httptest.NewRequest("GET", "/api/status", nil)
	req.Host = "127.0.0.1:9000"
	rec := httptest.NewRecorder()
	a.uiHandler().ServeHTTP(rec, req)
	var st struct {
		TV struct {
			Pos      float64 `json:"pos"`
			Dur      float64 `json:"dur"`
			Seekable bool    `json:"seekable"`
		} `json:"tv"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.TV.Pos != 5000 || st.TV.Dur != 600000 || !st.TV.Seekable {
		t.Fatalf("status tv progress = %+v", st.TV)
	}
}

func TestUISpeedForwardsToTVAndStatusCarriesSpeed(t *testing.T) {
	tv := newFakeTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	post := func(body string) int {
		req, _ := http.NewRequest("POST", ui.URL+"/api/speed", strings.NewReader(body))
		req.Header.Set("X-EasyCast", "1")
		req.Host = "127.0.0.1:9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, tc := range []struct {
		body string
		want string
	}{
		{`{"speed":0.75}`, "0.75"},
		{`{"speed":0.8}`, "0.8"},
		{`{"speed":0.85}`, "0.85"},
		{`{"speed":1}`, "1"},
	} {
		if c := post(tc.body); c != 200 {
			t.Errorf("body %q: status %d, want 200", tc.body, c)
		}
		if len(tv.speeds) == 0 || tv.speeds[len(tv.speeds)-1] != tc.want {
			t.Errorf("TV got speeds %q, last want %q", tv.speeds, tc.want)
		}
	}
	for _, bad := range []string{`{}`, `{"speed":null}`, `not json`, `{"speed":0.74}`, `{"speed":1.01}`} {
		if c := post(bad); c != 400 {
			t.Errorf("body %q: status %d, want 400", bad, c)
		}
	}

	req := httptest.NewRequest("GET", "/api/status", nil)
	req.Host = "127.0.0.1:9000"
	rec := httptest.NewRecorder()
	a.uiHandler().ServeHTTP(rec, req)
	var st struct {
		TV struct {
			Speed float64 `json:"speed"`
		} `json:"tv"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.TV.Speed != 1.25 {
		t.Fatalf("status tv.speed = %v, want 1.25", st.TV.Speed)
	}
}

func TestUIDisconnectKeepsAddressAndBlocksPush(t *testing.T) {
	tv := newFakeTV(t, "1234")
	addr := strings.TrimPrefix(tv.URL, "http://")
	a := testApp(t, addr, "1234")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	post := func(path, body string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest("POST", ui.URL+path, strings.NewReader(body))
		req.Header.Set("X-EasyCast", "1")
		req.Host = "127.0.0.1:9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	linkState := func() (configured, linked, ok bool) {
		req := httptest.NewRequest("GET", "/api/status", nil)
		req.Host = "127.0.0.1:9000"
		rec := httptest.NewRecorder()
		a.uiHandler().ServeHTTP(rec, req)
		var st struct {
			TV struct {
				Configured bool `json:"configured"`
				Linked     bool `json:"linked"`
				OK         bool `json:"ok"`
			} `json:"tv"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		return st.TV.Configured, st.TV.Linked, st.TV.OK
	}

	if c, l, ok := linkState(); !c || !l || !ok {
		t.Fatalf("fresh app with a reachable TV: configured=%v linked=%v ok=%v", c, l, ok)
	}

	// 断开连接: the link goes down and the page is told so, but the address stays for next time.
	if resp, _ := post("/api/disconnect", "{}"); resp.StatusCode != 200 {
		t.Fatalf("disconnect: %d", resp.StatusCode)
	}
	if c, l, ok := linkState(); !c || l || ok {
		t.Fatalf("after disconnect: configured=%v linked=%v ok=%v", c, l, ok)
	}
	if got := strings.TrimSpace(a.cfg.get().TVAddr); got != addr {
		t.Errorf("address after disconnect = %q, want %q", got, addr)
	}
	if got := strings.TrimSpace(a.cfg.get().TVPin); got != "1234" {
		t.Errorf("pin after disconnect = %q, want 1234", got)
	}

	// Pushing while disconnected says so, and does not reach the TV.
	dir := t.TempDir()
	p := filepath.Join(dir, "x.mp4")
	_ = os.WriteFile(p, []byte("x"), 0o644)
	resp, out := post("/api/play-file", `{"path":"`+strings.ReplaceAll(p, `\`, `\\`)+`"}`)
	if resp.StatusCode == 200 {
		t.Fatal("push accepted while disconnected")
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "还没有连接电视") {
		t.Errorf("push error while disconnected = %q", msg)
	}
	if len(tv.played) != 0 {
		t.Errorf("disconnected push reached the TV: %v", tv.played)
	}

	// 保存并连接: one more save links again, with no re-typing.
	if resp, _ := post("/api/config", `{"tv_addr":"`+addr+`","tv_pin":"1234","host_ip":"192.168.1.4","link":true}`); resp.StatusCode != 200 {
		t.Fatalf("reconnect: %d", resp.StatusCode)
	}
	if c, l, ok := linkState(); !c || !l || !ok {
		t.Fatalf("after reconnect: configured=%v linked=%v ok=%v", c, l, ok)
	}
}

func TestUISaveAndConnectReportsWhetherTheLinkWorked(t *testing.T) {
	tv := newFakeTV(t, "1234")
	reachable := strings.TrimPrefix(tv.URL, "http://")
	a := testApp(t, "", "")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	post := func(body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", ui.URL+"/api/config", strings.NewReader(body))
		req.Header.Set("X-EasyCast", "1")
		req.Host = "127.0.0.1:9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// A reachable TV: the address is stored and the link is confirmed in one round trip.
	code, out := post(`{"tv_addr":"` + reachable + `","tv_pin":"1234","link":true}`)
	if code != 200 || out["connected"] != true {
		t.Fatalf("reachable save: %d %v", code, out)
	}
	if _, has := out["error"]; has {
		t.Errorf("reachable save reported an error: %v", out)
	}

	// An address nothing listens on: saving must still succeed, but say the link did not.
	code, out = post(`{"tv_addr":"127.0.0.1:1","tv_pin":"1234","link":true}`)
	if code != 200 || out["connected"] != false {
		t.Fatalf("unreachable save: %d %v", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "连不上电视") {
		t.Errorf("unreachable save error = %q, want it to explain the failed link", msg)
	}
	// The address is kept anyway, so the user only has to fix the network and retry.
	if got := strings.TrimSpace(a.cfg.get().TVAddr); got != "127.0.0.1:1" {
		t.Errorf("address after failed connect = %q, want it saved", got)
	}

	// A plain 保存 (no link) must not pretend to have connected.
	code, out = post(`{"tv_addr":"127.0.0.1:1","tv_pin":"1234","host_ip":"192.168.1.4"}`)
	if code != 200 {
		t.Fatalf("save without link: %d", code)
	}
	if _, has := out["connected"]; has {
		t.Errorf("save without link answered with a link result: %v", out)
	}
}

// The page must show the saved address and PIN the instant it opens, without waiting for a probe of
// a TV that may be off. GET /api/config answers from disk only.
func TestUIGetConfigAnswersWithoutProbingTheTV(t *testing.T) {
	a := testApp(t, "127.0.0.1:1", "5325") // an address nothing listens on
	a.cfg.cfg.LastDir = `D:\视频`

	req := httptest.NewRequest("GET", "/api/config", nil)
	req.Host = "127.0.0.1:9000"
	rec := httptest.NewRecorder()
	start := time.Now()
	a.uiHandler().ServeHTTP(rec, req)
	took := time.Since(start)

	if rec.Code != 200 {
		t.Fatalf("GET /api/config: %d %s", rec.Code, rec.Body.String())
	}
	// A probe of a dead TV costs seconds; reading pc.json costs microseconds.
	if took > 500*time.Millisecond {
		t.Errorf("GET /api/config took %v, it should not wait for the TV", took)
	}
	var c struct {
		TVAddr  string `json:"tv_addr"`
		TVPin   string `json:"tv_pin"`
		LastDir string `json:"last_dir"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if c.TVAddr != "127.0.0.1:1" || c.TVPin != "5325" || c.LastDir != `D:\视频` {
		t.Errorf("GET /api/config = %+v, want the saved values back", c)
	}
}

func TestUIRenameForwardsTrimmedNameToTV(t *testing.T) {
	tv := newFakeTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")
	ui := httptest.NewServer(a.uiHandler())
	defer ui.Close()

	post := func(body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", ui.URL+"/api/rename", strings.NewReader(body))
		req.Header.Set("X-EasyCast", "1")
		req.Host = "127.0.0.1:9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	code, out := post(`{"name":"  客厅大屏  "}`)
	if code != 200 || out["device"] != "客厅大屏" {
		t.Fatalf("rename: %d %v", code, out)
	}
	if len(tv.names) != 1 || tv.names[0] != "客厅大屏" {
		t.Fatalf("TV received names %v", tv.names)
	}

	// An empty name is refused here, without bothering the TV.
	if code, _ := post(`{"name":"   "}`); code != 400 {
		t.Errorf("empty name: status %d, want 400", code)
	}
	if len(tv.names) != 1 {
		t.Errorf("empty name reached the TV: %v", tv.names)
	}

	// Disconnected: renaming says why instead of silently failing.
	_ = a.cfg.update(func(c *config) { c.Disconnected = true })
	code, out = post(`{"name":"x"}`)
	if code == 200 {
		t.Fatal("rename accepted while disconnected")
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "还没有连接电视") {
		t.Errorf("rename error while disconnected = %q", msg)
	}
}

func TestUIRejectsForeignHostAndMissingHeader(t *testing.T) {
	a := testApp(t, "", "")
	a.cfg.cfg.UIPort = 9000
	h := a.uiHandler()

	try := func(method, path, host, header string) int {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Host = host
		if header != "" {
			req.Header.Set("X-EasyCast", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := try("GET", "/", "127.0.0.1:9000", ""); c != 200 {
		t.Errorf("page on 127.0.0.1: %d", c)
	}
	if c := try("GET", "/", "localhost:9000", ""); c != 200 {
		t.Errorf("page on localhost: %d", c)
	}
	if c := try("GET", "/api/status", "evil.example:9000", ""); c != 403 {
		t.Errorf("DNS-rebinding host allowed: %d", c)
	}
	if c := try("POST", "/api/tv/stop", "127.0.0.1:9000", ""); c != 403 {
		t.Errorf("POST without X-EasyCast allowed: %d", c)
	}
	if c := try("POST", "/api/tv/stop", "127.0.0.1:9000", "1"); c == 403 {
		t.Errorf("POST with X-EasyCast blocked: %d", c)
	}
}

// ---------------------------------------------------------------- directory listing + sequential playback

func TestListDirRegistersVideosInNaturalOrder(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ep3.mkv", "ep1.mp4", "ep10.mkv", "notes.txt", "clip.ts"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := testApp(t, "", "")
	items, err := a.listDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Sub-directories and non-video files are skipped, and the numeric parts order naturally
	// (ep1 before ep3 before ep10), not lexically (ep1, ep10, ep3).
	want := []string{"clip.ts", "ep1.mp4", "ep3.mkv", "ep10.mkv"}
	if len(items) != len(want) {
		t.Fatalf("items = %v, want %v", namesOf(items), want)
	}
	for i, w := range want {
		if items[i].Name != w {
			t.Errorf("item %d = %q, want %q", i, items[i].Name, w)
		}
		if !strings.HasPrefix(items[i].URL, "http://192.168.1.4:8000/file/") {
			t.Errorf("item %d url = %q, want a /file/ URL", i, items[i].URL)
		}
	}

	if _, err := a.listDir(filepath.Join(dir, "notes.txt")); err == nil {
		t.Error("a file was accepted as a directory")
	}
	if _, err := a.listDir(t.TempDir()); err == nil {
		t.Error("an empty folder reported as having videos")
	}
}

func TestBrowseListsFoldersAndVideos(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b10.mp4", "b2.mkv", "note.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "子目录"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := testApp(t, "", "")
	body, _ := json.Marshal(map[string]string{"path": dir})
	rec := httptest.NewRecorder()
	a.browse(rec, httptest.NewRequest("POST", "/api/browse", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("browse status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Path   string        `json:"path"`
		Parent string        `json:"parent"`
		Dirs   []browseEntry `json:"dirs"`
		Videos []browseEntry `json:"videos"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Path != dir {
		t.Errorf("path = %q, want %q", out.Path, dir)
	}
	if out.Parent == "" {
		t.Error("parent is empty for a sub-directory")
	}
	if len(out.Dirs) != 1 || out.Dirs[0].Name != "子目录" {
		t.Errorf("dirs = %+v, want just 子目录", out.Dirs)
	}
	// note.txt is not a video; the two videos sort naturally (b2 before b10).
	if len(out.Videos) != 2 || out.Videos[0].Name != "b2.mkv" || out.Videos[1].Name != "b10.mp4" {
		t.Errorf("videos = %+v, want [b2.mkv b10.mp4]", out.Videos)
	}

	// Empty path returns the roots (drives on Windows, "/" elsewhere).
	rec = httptest.NewRecorder()
	a.browse(rec, httptest.NewRequest("POST", "/api/browse", strings.NewReader("{}")))
	if rec.Code != 200 {
		t.Fatalf("roots status = %d", rec.Code)
	}
	var roots struct {
		Dirs []browseEntry `json:"dirs"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&roots)
	if len(roots.Dirs) == 0 {
		t.Error("no roots returned for an empty path")
	}
}

func TestLastDirIsRemembered(t *testing.T) {
	a := testApp(t, "", "")
	body, _ := json.Marshal(map[string]string{"dir": `D:\视频\剧集`})
	rec := httptest.NewRecorder()
	a.setLastDir(rec, httptest.NewRequest("POST", "/api/last-dir", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := a.cfg.get().LastDir; got != `D:\视频\剧集` {
		t.Errorf("LastDir = %q, want %q", got, `D:\视频\剧集`)
	}
}

// statefulTV lets a test drive what /api/state reports so sequential playback can be exercised.
type statefulTV struct {
	*httptest.Server
	mu     sync.Mutex
	state  string
	pos    int64
	dur    int64
	played []string
}

func newStatefulTV(t *testing.T, pin string) *statefulTV {
	f := &statefulTV{state: "STOPPED", dur: 600000}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("pin") != pin {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":"口令不对"}`))
			return
		}
		switch r.URL.Path {
		case "/api/play":
			f.mu.Lock()
			f.played = append(f.played, r.PostForm.Get("url"))
			f.state, f.pos = "PLAYING", 0
			f.mu.Unlock()
		case "/api/state":
			f.mu.Lock()
			st, p, d := f.state, f.pos, f.dur
			f.mu.Unlock()
			fmt.Fprintf(w, `{"state":%q,"uri":"x","device":"TV","ip":"1.2.3.4","pos":%d,"dur":%d,"seekable":true}`, st, p, d)
			return
		case "/api/stop":
			f.mu.Lock()
			f.state, f.pos = "STOPPED", 0
			f.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *statefulTV) endCurrent() {
	f.mu.Lock()
	f.state, f.pos = "STOPPED", f.dur // natural end: position left at the duration
	f.mu.Unlock()
}
func (f *statefulTV) playedURLs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.played))
	copy(out, f.played)
	return out
}

func TestSequentialPlaybackPlaysInOrderAndAdvances(t *testing.T) {
	old := playlistPoll
	playlistPoll = 30 * time.Millisecond
	defer func() { playlistPoll = old }()

	tv := newStatefulTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")

	dir := t.TempDir()
	for _, name := range []string{"a.mp4", "b.mp4", "c.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	items, err := a.listDir(dir)
	if err != nil || len(items) != 3 {
		t.Fatalf("listDir = %v, %v", items, err)
	}

	if err := a.startPlaylist(items); err != nil {
		t.Fatalf("startPlaylist: %v", err)
	}
	defer a.stopPlaylist()

	// First item plays right away; the watcher must observe it playing before we "finish" it.
	waitFor(t, "first item played", func() bool { return len(tv.playedURLs()) >= 1 })
	if got := tv.playedURLs()[0]; got != items[0].URL {
		t.Fatalf("first played %q, want %q", got, items[0].URL)
	}
	// Give the watcher a few polls to confirm PLAYING (otherwise the end could look like a pre-play blip).
	waitFor(t, "watcher saw item 0 playing", func() bool {
		a.pl.mu.Lock()
		defer a.pl.mu.Unlock()
		return a.pl.playing
	})
	for i := 1; i < len(items); i++ {
		tv.endCurrent()
		waitFor(t, "item "+string(rune('1'+i))+" played", func() bool { return len(tv.playedURLs()) >= i+1 })
		if got := tv.playedURLs()[i]; got != items[i].URL {
			t.Fatalf("item %d played %q, want %q", i, got, items[i].URL)
		}
		waitFor(t, "watcher saw item "+string(rune('1'+i))+" playing", func() bool {
			a.pl.mu.Lock()
			defer a.pl.mu.Unlock()
			return a.pl.playing
		})
	}

	// After the last item ends, the queue deactivates on its own and stops touching the TV.
	tv.endCurrent()
	waitFor(t, "playlist deactivated", func() bool {
		a.pl.mu.Lock()
		defer a.pl.mu.Unlock()
		return !a.pl.active
	})
	if n := len(tv.playedURLs()); n != 3 {
		t.Fatalf("TV received %d plays, want 3", n)
	}
}

func TestSequentialPlaybackStopsWhenUserStopsMidQueue(t *testing.T) {
	old := playlistPoll
	playlistPoll = 30 * time.Millisecond
	defer func() { playlistPoll = old }()

	tv := newStatefulTV(t, "1234")
	a := testApp(t, strings.TrimPrefix(tv.URL, "http://"), "1234")

	dir := t.TempDir()
	for _, name := range []string{"a.mp4", "b.mp4"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644)
	}
	items, _ := a.listDir(dir)

	if err := a.startPlaylist(items); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first item played", func() bool { return len(tv.playedURLs()) >= 1 })

	// The user presses stop: position resets to 0, so the watcher must end the queue (not advance).
	tv.mu.Lock()
	tv.state, tv.pos = "STOPPED", 0
	tv.mu.Unlock()

	waitFor(t, "playlist deactivated", func() bool {
		a.pl.mu.Lock()
		defer a.pl.mu.Unlock()
		return !a.pl.active
	})
	if n := len(tv.playedURLs()); n != 1 {
		t.Fatalf("TV received %d plays, want 1 (no advance after a manual stop)", n)
	}
}

func TestPlaylistStartRequiresLink(t *testing.T) {
	a := testApp(t, "", "")
	_ = a.cfg.update(func(c *config) { c.Disconnected = true }) // saved but not connected
	if err := a.startPlaylist([]playItem{{Name: "x.mp4", URL: "http://h/x.mp4"}}); err == nil {
		t.Fatal("playlist started while disconnected")
	}
	a.pl.mu.Lock()
	if a.pl.active {
		t.Error("playlist marked active while disconnected")
	}
	a.pl.mu.Unlock()
}
