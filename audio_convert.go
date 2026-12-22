package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// errInvalidAudio marca uma entrada que o ffmpeg não consegue transformar em
// áudio. Tentar de novo com o mesmo arquivo não muda nada, então o handler
// responde 422 e quem chamou não fica reenviando.
var errInvalidAudio = errors.New("invalid audio input")

// errSourceFetch marca uma falha ao baixar a `url` recebida (rede, 403 de URL
// pré-assinada vencida, 5xx do bucket). É transitória: o handler responde 502.
var errSourceFetch = errors.New("could not fetch source audio")

// ffmpegTimeRe lê o `time=` das linhas de progresso do ffmpeg. Âncora no
// `time=`: o ffmpeg 7+ também imprime `elapsed=0:00:00.50`, que não é duração.
var ffmpegTimeRe = regexp.MustCompile(`time=(\S+)`)

var hmsRe = regexp.MustCompile(`^(\d+):(\d+):(\d+(?:\.\d+)?)$`)

// convertAudio converte o áudio em inputPath para o formato pedido e devolve a
// duração em segundos.
//
// A entrada é um arquivo, não `pipe:0`. O M4A gravado no Android
// (MediaRecorder) guarda o índice (`moov`) no fim do arquivo. Por pipe o
// ffmpeg acha o índice mas não volta para ler o áudio: avisa "partial file",
// sai com código 0 e escreve uma saída vazia.
func convertAudio(ctx context.Context, inputPath string, format string) ([]byte, int, audioFormatInfo, error) {
	info, err := resolveAudioFormat(format)
	if err != nil {
		return nil, 0, audioFormatInfo{}, err
	}
	st, err := os.Stat(inputPath)
	if err != nil {
		return nil, 0, info, fmt.Errorf("error reading input file: %v", err)
	}
	if st.Size() == 0 {
		return nil, 0, info, fmt.Errorf("%w: empty input", errInvalidAudio)
	}

	args := []string{"-hide_banner", "-nostdin", "-i", inputPath}
	args = append(args, info.FFmpegArgs...)
	args = append(args, "pipe:1")

	var out bytes.Buffer
	stderr, err := runFFmpeg(ctx, args, &out)
	if err != nil {
		return nil, 0, info, ffmpegFailure(err, stderr)
	}

	seconds, ok := parseFFmpegDuration(stderr)
	if !ok {
		return nil, 0, info, fmt.Errorf("%w: no audio decoded, details: %s", errInvalidAudio, stderrTail(stderr))
	}
	return out.Bytes(), int(seconds), info, nil
}

// ffmpegFailure classifica um erro do runFFmpeg. O ffmpeg terminou sozinho com
// erro: o arquivo é o problema (422). Morto por sinal (memória, deploy) é
// transitório e segue como 500. Timeout e cliente desconectado já vêm
// marcados.
func ffmpegFailure(err error, stderr string) error {
	if errors.Is(err, errConversionTimeout) || errors.Is(err, context.Canceled) {
		return err
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.Exited() {
		return fmt.Errorf("%w: %v, details: %s", errInvalidAudio, err, stderrTail(stderr))
	}
	return fmt.Errorf("error during conversion: %v, details: %s", err, stderrTail(stderr))
}

// parseFFmpegDuration lê o último `time=` do stderr. Sem `time=`, com `N/A`
// ou com zero, nada foi decodificado.
func parseFFmpegDuration(stderr string) (float64, bool) {
	all := ffmpegTimeRe.FindAllStringSubmatch(stderr, -1)
	if len(all) == 0 {
		return 0, false
	}
	m := hmsRe.FindStringSubmatch(all[len(all)-1][1])
	if m == nil {
		return 0, false
	}
	hours, _ := strconv.ParseFloat(m[1], 64)
	minutes, _ := strconv.ParseFloat(m[2], 64)
	seconds, _ := strconv.ParseFloat(m[3], 64)
	total := hours*3600 + minutes*60 + seconds
	return total, total > 0
}

// audioErrorStatus escolhe o status HTTP de um erro de entrada ou conversão.
func audioErrorStatus(err error) int {
	switch {
	case errors.Is(err, errSourceFetch):
		return http.StatusBadGateway
	case errors.Is(err, errInputTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errConversionTimeout):
		return http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		return statusClientClosedRequest
	case errors.Is(err, errInvalidAudio):
		return http.StatusUnprocessableEntity
	case strings.Contains(err.Error(), "unsupported format"),
		strings.Contains(err.Error(), "no file, base64 or URL provided"):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// stderrTail corta o stderr do ffmpeg para caber num log ou numa resposta.
func stderrTail(s string) string {
	s = strings.TrimSpace(s)
	const max = 600
	if len(s) > max {
		return "..." + s[len(s)-max:]
	}
	return s
}
