package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// statusClientClosedRequest é o 499 do nginx: o cliente desistiu antes da
// resposta. Ninguém lê, mas deixa o log distinguir de um 500.
const statusClientClosedRequest = 499

// errConversionTimeout: o ffmpeg passou de FFMPEG_TIMEOUT, ou a fila por uma
// vaga também. O handler responde 504.
var errConversionTimeout = errors.New("conversion timed out")

// errInputTooLarge: a entrada passou de MAX_INPUT_MB. O handler responde 413.
var errInputTooLarge = errors.New("input too large")

var (
	// ffmpegSlots limita quantos ffmpeg rodam ao mesmo tempo no pod. nil = sem
	// limite. Quem passa do limite espera na fila, não recebe erro: a CPU
	// segue saturada e o autoscaler continua vendo a carga.
	ffmpegSlots   chan struct{}
	ffmpegTimeout       = 120 * time.Second
	fetchTimeout        = 15 * time.Second
	maxInputBytes int64 = 20 << 20
	// shutdownTimeout é quanto o servidor espera as requisições em andamento
	// depois do SIGTERM. Deve caber no terminationGracePeriodSeconds do pod.
	shutdownTimeout = 30 * time.Second
)

const cgroupCPUMaxPath = "/sys/fs/cgroup/cpu.max"

func loadLimits() {
	concurrency := defaultFFmpegConcurrency()
	if v := os.Getenv("FFMPEG_MAX_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			concurrency = n
		} else {
			fmt.Printf("Invalid FFMPEG_MAX_CONCURRENCY %q, using %d\n", v, concurrency)
		}
	}
	setFFmpegConcurrency(concurrency)

	ffmpegTimeout = envDuration("FFMPEG_TIMEOUT", ffmpegTimeout)
	fetchTimeout = envDuration("FETCH_TIMEOUT", fetchTimeout)
	shutdownTimeout = envDuration("SHUTDOWN_TIMEOUT", shutdownTimeout)
	httpClient.Timeout = fetchTimeout

	if v := os.Getenv("MAX_INPUT_MB"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxInputBytes = int64(n) << 20
		} else {
			fmt.Printf("Invalid MAX_INPUT_MB %q, using %d MB\n", v, maxInputBytes>>20)
		}
	}

	fmt.Printf("Limits: ffmpeg concurrency=%d (0 = unlimited), ffmpeg timeout=%s, fetch timeout=%s, max input=%d MB, shutdown timeout=%s\n",
		concurrency, ffmpegTimeout, fetchTimeout, maxInputBytes>>20, shutdownTimeout)
}

func envDuration(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		fmt.Printf("Invalid %s %q, using %s\n", name, v, def)
		return def
	}
	return d
}

// defaultFFmpegConcurrency usa o limite de CPU do container. O
// runtime.NumCPU() do Go 1.22 enxerga os núcleos do nó, não o limite do pod.
func defaultFFmpegConcurrency() int {
	if n, ok := cgroupCPULimit(cgroupCPUMaxPath); ok {
		return n
	}
	return runtime.NumCPU()
}

// cgroupCPULimit lê o cpu.max do cgroup v2 ("<quota> <period>" ou
// "max <period>") e arredonda a cota para cima, com mínimo 1.
func cgroupCPULimit(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 || fields[0] == "max" {
		return 0, false
	}
	quota, err1 := strconv.ParseFloat(fields[0], 64)
	period, err2 := strconv.ParseFloat(fields[1], 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return 0, false
	}
	n := int((quota + period - 1) / period)
	if n < 1 {
		n = 1
	}
	return n, true
}

func setFFmpegConcurrency(n int) {
	if n <= 0 {
		ffmpegSlots = nil
		return
	}
	ffmpegSlots = make(chan struct{}, n)
}

// acquireFFmpeg espera uma vaga para rodar o ffmpeg. Devolve a função que
// libera a vaga.
func acquireFFmpeg(ctx context.Context) (func(), error) {
	slots := ffmpegSlots
	if slots == nil {
		return func() {}, nil
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runFFmpeg roda o ffmpeg dentro do limite de concorrência e de tempo. A
// espera na fila e a conversão têm, cada uma, até FFMPEG_TIMEOUT. Se o cliente
// desconectar, o ffmpeg é morto. Devolve o stderr, de onde sai a duração.
func runFFmpeg(ctx context.Context, args []string, stdout io.Writer) (string, error) {
	waitCtx, cancelWait := context.WithTimeout(ctx, ffmpegTimeout)
	release, err := acquireFFmpeg(waitCtx)
	cancelWait()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("conversion aborted: %w", ctx.Err())
		}
		return "", fmt.Errorf("%w: no free ffmpeg slot after %s", errConversionTimeout, ffmpegTimeout)
	}
	defer release()

	runCtx, cancel := context.WithTimeout(ctx, ffmpegTimeout)
	defer cancel()

	var stderr bytes.Buffer
	cmd := exec.CommandContext(runCtx, "ffmpeg", args...)
	cmd.Stdout = stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return stderr.String(), fmt.Errorf("conversion aborted: %w", ctx.Err())
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			return stderr.String(), fmt.Errorf("%w after %s", errConversionTimeout, ffmpegTimeout)
		}
	}
	return stderr.String(), err
}

// limitBody corta o corpo da requisição. O teto é maior que MAX_INPUT_MB
// porque o base64 ocupa 4/3 do binário, mais os outros campos do form.
func limitBody() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxInputBytes*4/3+(1<<20))
		}
		c.Next()
	}
}

// copyLimited copia no máximo MAX_INPUT_MB e acusa errInputTooLarge se a
// origem tiver mais que isso.
func copyLimited(dst io.Writer, src io.Reader) error {
	n, err := io.Copy(dst, io.LimitReader(src, maxInputBytes+1))
	if err != nil {
		return err
	}
	if n > maxInputBytes {
		return tooLargeError()
	}
	return nil
}

func tooLargeError() error {
	return fmt.Errorf("%w: limit is %d MB", errInputTooLarge, maxInputBytes>>20)
}

func isBodyTooLarge(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe) || (err != nil && strings.Contains(err.Error(), "request body too large"))
}
