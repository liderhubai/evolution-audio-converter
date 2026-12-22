package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/joho/godotenv"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	apiKey string
	// httpClient baixa a `url` recebida. O timeout vem de FETCH_TIMEOUT.
	httpClient = &http.Client{Timeout: fetchTimeout}
	// apiClient fala com OpenAI e Groq.
	apiClient                    = &http.Client{Timeout: 60 * time.Second}
	allowedOrigins               []string
	enableTranscription          bool
	transcriptionProvider        string
	openaiAPIKey                 string
	groqAPIKey                   string
	defaultTranscriptionLanguage string
	enableS3Storage              bool
	s3Endpoint                   string
	s3AccessKey                  string
	s3SecretKey                  string
	s3BucketName                 string
	s3Region                     string
	s3UseSSL                     bool
	s3Client                     *minio.Client
	s3URLExpiration              time.Duration
)

// ffmpegDurationRe lê a duração da entrada no cabeçalho do ffmpeg.
var ffmpegDurationRe = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+\.\d+)`)

func loadConfig() {
	devMode := flag.Bool("dev", false, "Run in development mode")
	flag.Parse()

	if *devMode {
		err := godotenv.Load()
		if err != nil {
			fmt.Println("Error loading .env file")
		} else {
			fmt.Println(".env file loaded successfully")
		}
	}

	loadLimits()

	apiKey = os.Getenv("API_KEY")
	if apiKey == "" {
		fmt.Println("API_KEY not configured in .env file")
	}

	allowOriginsEnv := os.Getenv("CORS_ALLOW_ORIGINS")
	if allowOriginsEnv != "" {
		allowedOrigins = strings.Split(allowOriginsEnv, ",")
		fmt.Printf("Allowed origins: %v\n", allowedOrigins)
	} else {
		allowedOrigins = []string{"*"}
		fmt.Println("No specific origins configured, allowing all (*)")
	}

	enableTranscription = os.Getenv("ENABLE_TRANSCRIPTION") == "true"
	transcriptionProvider = os.Getenv("TRANSCRIPTION_PROVIDER")
	openaiAPIKey = os.Getenv("OPENAI_API_KEY")
	groqAPIKey = os.Getenv("GROQ_API_KEY")
	defaultTranscriptionLanguage = os.Getenv("TRANSCRIPTION_LANGUAGE")

	// Configuração do S3
	enableS3Storage = os.Getenv("ENABLE_S3_STORAGE") == "true"
	if enableS3Storage {
		s3Endpoint = os.Getenv("S3_ENDPOINT")
		s3AccessKey = os.Getenv("S3_ACCESS_KEY")
		s3SecretKey = os.Getenv("S3_SECRET_KEY")
		s3BucketName = os.Getenv("S3_BUCKET_NAME")
		s3Region = os.Getenv("S3_REGION")
		s3UseSSL = os.Getenv("S3_USE_SSL") == "true"

		// Parse URL expiration duration, default to 24 hours
		expiration := os.Getenv("S3_URL_EXPIRATION")
		if expiration == "" {
			expiration = "24h"
		}
		var err error
		s3URLExpiration, err = time.ParseDuration(expiration)
		if err != nil {
			fmt.Printf("Invalid S3_URL_EXPIRATION format, using default 24h: %v\n", err)
			s3URLExpiration = 24 * time.Hour
		}

		// Initialize MinIO client
		minioClient, err := minio.New(s3Endpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(s3AccessKey, s3SecretKey, ""),
			Secure: s3UseSSL,
			Region: s3Region,
		})
		if err != nil {
			fmt.Printf("Error initializing S3 client: %v\n", err)
			return
		}
		s3Client = minioClient

		// Create bucket if it doesn't exist
		exists, err := s3Client.BucketExists(context.Background(), s3BucketName)
		if err != nil {
			fmt.Printf("Error checking bucket existence: %v\n", err)
			return
		}

		if !exists {
			err = s3Client.MakeBucket(context.Background(), s3BucketName, minio.MakeBucketOptions{Region: s3Region})
			if err != nil {
				fmt.Printf("Error creating bucket: %v\n", err)
				return
			}
			fmt.Printf("Created bucket: %s\n", s3BucketName)
		}
	}
}

func validateAPIKey(c *gin.Context) bool {
	if apiKey == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal server error"})
		return false
	}

	requestApiKey := c.GetHeader("apikey")
	if requestApiKey == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "API_KEY not provided"})
		return false
	}

	if subtle.ConstantTimeCompare([]byte(requestApiKey), []byte(apiKey)) != 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid API_KEY"})
		return false
	}

	return true
}

// videoArgs devolve os argumentos de codificação de cada formato de vídeo.
func videoArgs(format string) []string {
	switch format {
	case "webm":
		return []string{
			"-c:v", "libvpx-vp9", "-crf", "30", "-b:v", "0",
			"-row-mt", "1", "-deadline", "good", "-cpu-used", "5",
			"-c:a", "libopus", "-b:a", "128k",
			"-pix_fmt", "yuv420p",
		}
	case "avi":
		return []string{
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-c:a", "mp3", "-b:a", "128k",
			"-pix_fmt", "yuv420p",
		}
	default: // mp4
		return []string{
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-c:a", "aac", "-b:a", "128k",
			"-movflags", "+faststart",
			"-pix_fmt", "yuv420p",
		}
	}
}

func convertVideo(ctx context.Context, inputPath string, format string) ([]byte, int, error) {
	// A saída vai para arquivo: o +faststart do mp4 precisa voltar no arquivo
	// para mover o índice.
	tempOutputFile, err := os.CreateTemp("", "video-output-*."+format)
	if err != nil {
		return nil, 0, fmt.Errorf("error creating temp output file: %v", err)
	}
	defer os.Remove(tempOutputFile.Name())
	tempOutputFile.Close()

	args := []string{"-y", "-nostdin",
		"-analyzeduration", "100000000",
		"-probesize", "100000000",
		"-i", inputPath,
	}
	args = append(args, videoArgs(format)...)
	args = append(args, "-max_muxing_queue_size", "9999", tempOutputFile.Name())

	stderr, err := runFFmpeg(ctx, args, nil)
	if err != nil {
		return nil, 0, conversionFailure("video", err, stderr)
	}

	convertedData, err := os.ReadFile(tempOutputFile.Name())
	if err != nil {
		return nil, 0, fmt.Errorf("error reading converted file: %v", err)
	}

	return convertedData, videoDuration(stderr), nil
}

// videoDuration lê a duração do cabeçalho `Duration:` e, sem ele, do último
// `time=` do progresso.
func videoDuration(stderr string) int {
	if m := ffmpegDurationRe.FindStringSubmatch(stderr); len(m) == 4 {
		hours, _ := strconv.ParseFloat(m[1], 64)
		minutes, _ := strconv.ParseFloat(m[2], 64)
		seconds, _ := strconv.ParseFloat(m[3], 64)
		if d := int(hours*3600 + minutes*60 + seconds); d > 0 {
			return d
		}
	}
	seconds, _ := parseFFmpegDuration(stderr)
	return int(seconds)
}

// imageArgs devolve os argumentos de codificação de cada formato de imagem.
func imageArgs(format string) []string {
	switch format {
	case "png":
		return []string{"-vcodec", "png", "-pix_fmt", "rgba"}
	case "webp":
		return []string{"-c:v", "libwebp", "-quality", "80", "-pix_fmt", "yuva420p"}
	case "gif":
		// A paleta precisa da imagem duas vezes (gerar e aplicar): split num
		// filtergraph complexo. Com -vf o ffmpeg recusa as duas entradas.
		return []string{"-filter_complex", "[0:v]split[a][b];[a]palettegen=stats_mode=single[p];[b][p]paletteuse=new=1"}
	default: // jpg, jpeg
		return []string{"-q:v", "2", "-vcodec", "mjpeg", "-pix_fmt", "yuvj420p"}
	}
}

func convertImage(ctx context.Context, inputPath string, format string) ([]byte, error) {
	outputExt := format
	if format == "jpg" {
		outputExt = "jpeg"
	}
	tempOutputFile, err := os.CreateTemp("", "image-output-*."+outputExt)
	if err != nil {
		return nil, fmt.Errorf("error creating temp output file: %v", err)
	}
	defer os.Remove(tempOutputFile.Name())
	tempOutputFile.Close()

	args := []string{"-y", "-nostdin", "-i", inputPath}
	args = append(args, imageArgs(format)...)
	args = append(args, tempOutputFile.Name())

	stderr, err := runFFmpeg(ctx, args, nil)
	if err != nil {
		return nil, conversionFailure("image", err, stderr)
	}

	convertedData, err := os.ReadFile(tempOutputFile.Name())
	if err != nil {
		return nil, fmt.Errorf("error reading converted file: %v", err)
	}

	return convertedData, nil
}

// conversionFailure mantém timeout e cliente desconectado marcados (504/499);
// o resto de vídeo e imagem segue como 500.
func conversionFailure(kind string, err error, stderr string) error {
	if errors.Is(err, errConversionTimeout) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("error during %s conversion: %v, details: %s", kind, err, stderrTail(stderr))
}

// fetchToFile baixa a `url` para w, até MAX_INPUT_MB.
func fetchToFile(ctx context.Context, url string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", errSourceFetch, err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errSourceFetch, err)
	}
	defer resp.Body.Close()

	// Sem isto, um 403 de URL vencida virava "áudio" e chegava ao ffmpeg.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: status %d", errSourceFetch, resp.StatusCode)
	}
	if resp.ContentLength > maxInputBytes {
		return tooLargeError()
	}

	if err := copyLimited(w, resp.Body); err != nil {
		if errors.Is(err, errInputTooLarge) {
			return err
		}
		return fmt.Errorf("%w: %v", errSourceFetch, err)
	}
	return nil
}

// inputErrorStatus: arquivo grande demais é 413; falha ao baixar a URL é
// transitória (502); o resto é pedido mal formado (400).
func inputErrorStatus(err error) int {
	switch {
	case errors.Is(err, errInputTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errSourceFetch):
		return http.StatusBadGateway
	default:
		return http.StatusBadRequest
	}
}

// saveInput grava a entrada (file, base64 ou url) num arquivo temporário, sem
// passar o conteúdo inteiro pela memória. Quem chama deve rodar cleanup.
func saveInput(c *gin.Context) (string, func(), error) {
	tmp, err := os.CreateTemp("", "input-*")
	if err != nil {
		return "", nil, fmt.Errorf("error creating temp input file: %v", err)
	}
	cleanup := func() { os.Remove(tmp.Name()) }

	err = writeInput(c, tmp)
	if closeErr := tmp.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("error writing temp input file: %v", closeErr)
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return tmp.Name(), cleanup, nil
}

func writeInput(c *gin.Context, w io.Writer) error {
	// Lê o form aqui para ver o erro: o gin engole o "body too large" e o
	// pedido viraria "no file" (400).
	if err := c.Request.ParseMultipartForm(multipartMemory); err != nil &&
		!errors.Is(err, http.ErrNotMultipart) {
		if isBodyTooLarge(err) {
			return tooLargeError()
		}
		return fmt.Errorf("invalid form: %v", err)
	}

	if fh, err := c.FormFile("file"); err == nil {
		if fh.Size > maxInputBytes {
			return tooLargeError()
		}
		f, err := fh.Open()
		if err != nil {
			return fmt.Errorf("error opening uploaded file: %v", err)
		}
		defer f.Close()
		return copyLimited(w, f)
	}

	if base64Data := c.PostForm("base64"); base64Data != "" {
		err := copyLimited(w, base64.NewDecoder(base64.StdEncoding, strings.NewReader(base64Data)))
		if err != nil && !errors.Is(err, errInputTooLarge) {
			return fmt.Errorf("invalid base64: %v", err)
		}
		return err
	}

	if url := c.PostForm("url"); url != "" {
		return fetchToFile(c.Request.Context(), url, w)
	}

	return errors.New("no file, base64 or URL provided")
}

// multipartMemory é quanto do form multipart fica em memória antes de o Go
// passar para disco. Igual ao padrão do gin.
const multipartMemory = 32 << 20

func transcribeAudio(ctx context.Context, audioData []byte, filename string, language string) (string, error) {
	if !enableTranscription {
		return "", errors.New("transcription is not enabled")
	}

	// Se nenhum idioma foi especificado, use o padrão do .env
	if language == "" {
		language = defaultTranscriptionLanguage
	}

	switch transcriptionProvider {
	case "openai":
		if openaiAPIKey == "" {
			return "", errors.New("OpenAI API key not configured")
		}
		return transcribeWhisper(ctx, "OpenAI", "https://api.openai.com/v1/audio/transcriptions", openaiAPIKey,
			[][2]string{{"model", "whisper-1"}, {"language", language}},
			audioData, filename)
	case "groq":
		if groqAPIKey == "" {
			return "", errors.New("Groq API key not configured")
		}
		return transcribeWhisper(ctx, "Groq", "https://api.groq.com/openai/v1/audio/transcriptions", groqAPIKey,
			[][2]string{
				{"model", "whisper-large-v3-turbo"}, // modelo mais rápido e com bom custo-benefício
				{"language", language},
				{"response_format", "json"},
				{"temperature", "0.0"}, // mais preciso
			},
			audioData, filename)
	default:
		return "", errors.New("invalid transcription provider")
	}
}

// transcribeWhisper envia o áudio para uma API compatível com a de
// transcrição da OpenAI. Campos com valor vazio não são enviados.
func transcribeWhisper(ctx context.Context, provider, endpoint, key string, fields [][2]string, audioData []byte, filename string) (string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// A API detecta o formato pela extensão do nome do arquivo.
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(audioData); err != nil {
		return "", err
	}
	for _, f := range fields {
		if f[1] != "" {
			writer.WriteField(f[0], f[1])
		}
	}
	if err := writer.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := apiClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("erro na API %s (status %d): %s", provider, resp.StatusCode, string(bodyBytes))
	}

	var result struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.Text, nil
}

func uploadToS3(ctx context.Context, data []byte, format string, mediaType string, contentTypeOverride ...string) (string, error) {
	if !enableS3Storage || s3Client == nil {
		return "", errors.New("S3 storage is not enabled or properly configured")
	}

	// UUID: único mesmo com requisições simultâneas e impossível de adivinhar.
	filename := fmt.Sprintf("%s.%s", uuid.NewString(), format)

	var contentType string
	if len(contentTypeOverride) > 0 && contentTypeOverride[0] != "" {
		contentType = contentTypeOverride[0]
	} else {
		switch mediaType {
		case "video":
			contentType = fmt.Sprintf("video/%s", format)
		case "image":
			if format == "jpg" {
				contentType = "image/jpeg"
			} else {
				contentType = fmt.Sprintf("image/%s", format)
			}
		default: // audio
			contentType = fmt.Sprintf("audio/%s", format)
		}
	}

	_, err := s3Client.PutObject(
		ctx,
		s3BucketName,
		filename,
		bytes.NewReader(data),
		int64(len(data)),
		minio.PutObjectOptions{ContentType: contentType},
	)
	if err != nil {
		return "", fmt.Errorf("error uploading to S3: %v", err)
	}

	url, err := s3Client.PresignedGetObject(ctx, s3BucketName, filename, s3URLExpiration, nil)
	if err != nil {
		return "", fmt.Errorf("error generating presigned URL: %v", err)
	}

	return url.String(), nil
}

func processAudio(c *gin.Context) {
	if !validateAPIKey(c) {
		return
	}

	inputPath, cleanup, err := saveInput(c)
	if err != nil {
		c.JSON(inputErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	defer cleanup()

	format := c.DefaultPostForm("format", "ogg")
	ctx := c.Request.Context()

	convertedData, duration, info, err := convertAudio(ctx, inputPath, format)
	if err != nil {
		fmt.Printf("Audio conversion failed (format=%s): %v\n", format, err)
		c.JSON(audioErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	response := gin.H{
		"duration": duration,
		"format":   info.Key,
	}

	// Upload e transcrição não dependem um do outro: rodam em paralelo.
	var (
		wg                 sync.WaitGroup
		s3URL, transcript  string
		s3Err, transcrErr  error
		wantTranscription  = c.DefaultPostForm("transcribe", "false") == "true"
		transcriptLanguage = c.DefaultPostForm("language", "")
	)
	if enableS3Storage {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s3URL, s3Err = uploadToS3(ctx, convertedData, info.Ext, "audio", info.MIME)
		}()
	}
	if wantTranscription {
		wg.Add(1)
		go func() {
			defer wg.Done()
			transcript, transcrErr = transcribeAudio(ctx, convertedData, "audio."+info.Ext, transcriptLanguage)
		}()
	}
	wg.Wait()

	if enableS3Storage && s3Err == nil {
		response["url"] = s3URL
	} else {
		if s3Err != nil {
			// Fallback to base64 if S3 upload fails
			fmt.Printf("Error uploading to S3: %v\n", s3Err)
		}
		response["audio"] = base64.StdEncoding.EncodeToString(convertedData)
	}

	if wantTranscription {
		if transcrErr != nil {
			fmt.Printf("Error in transcription: %v\n", transcrErr)
		} else {
			response["transcription"] = transcript
		}
	}

	c.JSON(http.StatusOK, response)
}

func processAudioBinary(c *gin.Context) {
	if !validateAPIKey(c) {
		return
	}

	inputPath, cleanup, err := saveInput(c)
	if err != nil {
		c.JSON(inputErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	defer cleanup()

	format := c.DefaultPostForm("format", "ogg")
	convertedData, duration, info, err := convertAudio(c.Request.Context(), inputPath, format)
	if err != nil {
		fmt.Printf("Audio conversion failed (format=%s): %v\n", format, err)
		c.JSON(audioErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	filename := fmt.Sprintf("audio.%s", info.Ext)
	c.Header("Content-Type", info.MIME)
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.Header("X-Audio-Duration", strconv.Itoa(duration))
	c.Header("X-Audio-Format", info.Key)
	c.Header("Content-Length", strconv.Itoa(len(convertedData)))
	c.Data(http.StatusOK, info.MIME, convertedData)
}

func transcribeOnly(c *gin.Context) {
	if !validateAPIKey(c) {
		return
	}

	inputPath, cleanup, err := saveInput(c)
	if err != nil {
		c.JSON(inputErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	defer cleanup()

	// Converter para ogg primeiro
	ctx := c.Request.Context()
	convertedData, _, info, err := convertAudio(ctx, inputPath, "ogg")
	if err != nil {
		c.JSON(audioErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	// Pega o idioma da requisição ou usa vazio para usar o padrão do .env
	language := c.DefaultPostForm("language", "")
	transcription, err := transcribeAudio(ctx, convertedData, "audio."+info.Ext, language)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"transcription": transcription,
	})
}

func processVideo(c *gin.Context) {
	if !validateAPIKey(c) {
		return
	}

	inputPath, cleanup, err := saveInput(c)
	if err != nil {
		c.JSON(inputErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	defer cleanup()

	format := c.DefaultPostForm("format", "mp4")
	ctx := c.Request.Context()

	convertedData, duration, err := convertVideo(ctx, inputPath, format)
	if err != nil {
		c.JSON(audioErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	response := gin.H{
		"duration": duration,
		"format":   format,
	}

	// Handle S3 upload if enabled
	if enableS3Storage {
		url, err := uploadToS3(ctx, convertedData, format, "video")
		if err != nil {
			fmt.Printf("Error uploading to S3: %v\n", err)
			// Fallback to base64 if S3 upload fails
			response["video"] = base64.StdEncoding.EncodeToString(convertedData)
		} else {
			response["url"] = url
		}
	} else {
		response["video"] = base64.StdEncoding.EncodeToString(convertedData)
	}

	c.JSON(http.StatusOK, response)
}

func processImage(c *gin.Context) {
	if !validateAPIKey(c) {
		return
	}

	inputPath, cleanup, err := saveInput(c)
	if err != nil {
		c.JSON(inputErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	defer cleanup()

	format := c.DefaultPostForm("format", "jpg")
	ctx := c.Request.Context()

	convertedData, err := convertImage(ctx, inputPath, format)
	if err != nil {
		c.JSON(audioErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	response := gin.H{
		"format": format,
	}

	// Handle S3 upload if enabled
	if enableS3Storage {
		url, err := uploadToS3(ctx, convertedData, format, "image")
		if err != nil {
			fmt.Printf("Error uploading to S3: %v\n", err)
			// Fallback to base64 if S3 upload fails
			response["image"] = base64.StdEncoding.EncodeToString(convertedData)
		} else {
			response["url"] = url
		}
	} else {
		response["image"] = base64.StdEncoding.EncodeToString(convertedData)
	}

	c.JSON(http.StatusOK, response)
}

func newRouter() *gin.Engine {
	router := gin.Default()
	router.MaxMultipartMemory = multipartMemory

	config := cors.DefaultConfig()
	config.AllowOrigins = allowedOrigins
	config.AllowMethods = []string{"POST", "GET", "OPTIONS"}
	config.AllowHeaders = []string{"Origin", "Content-Type", "Accept", "Authorization", "apikey"}
	config.AllowCredentials = true

	router.Use(cors.New(config))
	router.Use(limitBody())

	router.POST("/process-audio", processAudio)
	router.POST("/process-audio/binary", processAudioBinary)
	router.POST("/process-video", processVideo)
	router.POST("/process-image", processImage)
	router.POST("/transcribe", transcribeOnly)

	return router
}

func main() {
	loadConfig()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Sem WriteTimeout: cortaria conversões longas. O limite delas é o
	// FFMPEG_TIMEOUT.
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           newRouter(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// SIGTERM chega quando o cluster tira o pod (scale down, deploy).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	if err := serve(ctx, srv, shutdownTimeout); err != nil {
		fmt.Printf("Server error: %v\n", err)
		os.Exit(1)
	}
}

// serve atende até ctx acabar e então desliga de forma graciosa: para de
// aceitar conexões e espera as conversões em andamento por até timeout.
// Passado o prazo, fecha as conexões que sobraram; o ctx dessas requisições é
// cancelado e o ffmpeg delas morre junto.
func serve(ctx context.Context, srv *http.Server, timeout time.Duration) error {
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	fmt.Printf("Shutting down, waiting up to %s for requests in progress\n", timeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		fmt.Printf("Shutdown timed out, closing remaining connections: %v\n", err)
		srv.Close()
		return nil
	}
	fmt.Println("Shutdown complete")
	return nil
}
