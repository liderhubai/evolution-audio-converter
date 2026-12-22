package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestCgroupCPULimit(t *testing.T) {
	cases := []struct {
		content string
		want    int
		ok      bool
	}{
		{"max 100000\n", 0, false},
		{"200000 100000\n", 2, true},
		{"150000 100000\n", 2, true}, // 1,5 CPU arredonda para cima
		{"50000 100000\n", 1, true},
		{"lixo", 0, false},
	}
	for _, tc := range cases {
		p := filepath.Join(t.TempDir(), "cpu.max")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := cgroupCPULimit(p)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("cgroupCPULimit(%q) = %d,%v; quer %d,%v", tc.content, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := cgroupCPULimit(filepath.Join(t.TempDir(), "nao-existe")); ok {
		t.Fatal("arquivo ausente deveria dar ok=false")
	}
}

func withConcurrency(t *testing.T, n int) {
	t.Helper()
	prev := ffmpegSlots
	setFFmpegConcurrency(n)
	t.Cleanup(func() { ffmpegSlots = prev })
}

func TestAcquireFFmpeg_WaitsForFreeSlot(t *testing.T) {
	withConcurrency(t, 1)

	release, err := acquireFFmpeg(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Com a única vaga ocupada, a segunda espera até o ctx acabar.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := acquireFFmpeg(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("segunda vaga: erro = %v, quer DeadlineExceeded", err)
	}

	// Liberada a vaga, quem está esperando entra.
	got := make(chan error, 1)
	go func() {
		r, err := acquireFFmpeg(context.Background())
		if err == nil {
			r()
		}
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("a vaga liberada não foi para quem esperava")
	}
}

func TestAcquireFFmpeg_Unlimited(t *testing.T) {
	withConcurrency(t, 0)
	for i := 0; i < 100; i++ {
		if _, err := acquireFFmpeg(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConvertAudio_TimeoutIs504(t *testing.T) {
	data := makeM4A(t, "120", false)
	prev := ffmpegTimeout
	ffmpegTimeout = 10 * time.Millisecond
	t.Cleanup(func() { ffmpegTimeout = prev })

	_, _, _, err := convertAudio(context.Background(), writeFixture(t, data), "ogg")
	if !errors.Is(err, errConversionTimeout) {
		t.Fatalf("erro = %v, quer errConversionTimeout", err)
	}
	if got := audioErrorStatus(err); got != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, quer 504", got)
	}
}

func TestConvertImage_GIF(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg não instalado")
	}
	png := filepath.Join(t.TempDir(), "in.png")
	if b, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=64x64:rate=1", "-frames:v", "1", png).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v: %s", err, b)
	}
	out, err := convertImage(context.Background(), png, "gif")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, []byte("GIF8")) {
		t.Fatalf("saída não é GIF: %q", out[:min(len(out), 8)])
	}
}

// testRouter sobe o router com uma API key e um limite de entrada pequeno.
func testRouter(t *testing.T, limit int64) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevKey, prevLimit, prevOrigins := apiKey, maxInputBytes, allowedOrigins
	apiKey, maxInputBytes, allowedOrigins = "test-key", limit, []string{"*"}
	t.Cleanup(func() { apiKey, maxInputBytes, allowedOrigins = prevKey, prevLimit, prevOrigins })
	return newRouter()
}

func doRequest(r http.Handler, body *bytes.Buffer, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/process-audio/binary", body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("apikey", "test-key")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func multipartBody(t *testing.T, file []byte, fields map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	part, err := mw.CreateFormFile("file", "audio.m4a")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(file)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	mw.Close()
	return body, mw.FormDataContentType()
}

func formBody(fields map[string]string) (*bytes.Buffer, string) {
	v := url.Values{}
	for k, val := range fields {
		v.Set(k, val)
	}
	return bytes.NewBufferString(v.Encode()), "application/x-www-form-urlencoded"
}

func TestInputTooLargeIs413(t *testing.T) {
	const limit = 1 << 20 // 1 MB
	big := bytes.Repeat([]byte("a"), limit+1)

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			// Sem Content-Length: o limite tem que valer na cópia.
			w.(http.Flusher).Flush()
		}
		w.Write(big)
	}))
	defer src.Close()

	cases := map[string]func() (*bytes.Buffer, string){
		"multipart dentro do teto do corpo": func() (*bytes.Buffer, string) { return multipartBody(t, big, nil) },
		"multipart acima do teto do corpo": func() (*bytes.Buffer, string) {
			return multipartBody(t, bytes.Repeat([]byte("a"), 2*limit), nil)
		},
		"base64": func() (*bytes.Buffer, string) {
			return formBody(map[string]string{"base64": base64.StdEncoding.EncodeToString(big)})
		},
		"url com Content-Length": func() (*bytes.Buffer, string) {
			return formBody(map[string]string{"url": src.URL + "/plain"})
		},
		"url chunked": func() (*bytes.Buffer, string) {
			return formBody(map[string]string{"url": src.URL + "/chunked"})
		},
	}
	for name, build := range cases {
		r := testRouter(t, limit)
		body, ct := build()
		w := doRequest(r, body, ct)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s: status = %d, quer 413; corpo: %s", name, w.Code, w.Body.String())
		}
	}
}

func TestProcessAudioBinary_EndToEnd(t *testing.T) {
	data := makeM4A(t, "4", false)
	r := testRouter(t, 20<<20)

	cases := map[string]func() (*bytes.Buffer, string){
		"multipart": func() (*bytes.Buffer, string) {
			return multipartBody(t, data, map[string]string{"format": "ogg"})
		},
		"base64": func() (*bytes.Buffer, string) {
			return formBody(map[string]string{"format": "ogg", "base64": base64.StdEncoding.EncodeToString(data)})
		},
	}
	for name, build := range cases {
		body, ct := build()
		w := doRequest(r, body, ct)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d; corpo: %s", name, w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Audio-Duration"); got != "4" {
			t.Fatalf("%s: duração = %s, quer 4", name, got)
		}
		if !strings.HasPrefix(w.Body.String(), "OggS") {
			t.Fatalf("%s: saída não é ogg", name)
		}
	}

	// base64 inválido é pedido mal formado.
	body, ct := formBody(map[string]string{"base64": "%%%não-é-base64"})
	if w := doRequest(r, body, ct); w.Code != http.StatusBadRequest {
		t.Fatalf("base64 inválido: status = %d, quer 400", w.Code)
	}
}
