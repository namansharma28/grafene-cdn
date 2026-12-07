package cdn

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"golang.org/x/image/draw"
)

const (
	maxUploadBytes = 4 << 20 // 4 MB (fits Vercel serverless body limit)
	maxResizeDim   = 2400
)

var allowedMIMEs = map[string]string{
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/webp":      ".webp",
	"image/gif":       ".gif",
	"image/svg+xml":   ".svg",
	"application/pdf": ".pdf",
}

type service struct {
	client       *s3.Client
	presign      *s3.PresignClient
	bucket       string
	cdnPublicURL string
	apiKey       string
}

var (
	once     sync.Once
	instance *service
	initErr  error
)

func getService() (*service, error) {
	once.Do(func() {
		endpoint := strings.TrimSpace(os.Getenv("S3_ENDPOINT"))
		region := strings.TrimSpace(os.Getenv("S3_REGION"))
		bucket := strings.TrimSpace(os.Getenv("S3_BUCKET"))
		accessKey := strings.TrimSpace(os.Getenv("S3_ACCESS_KEY_ID"))
		secretKey := strings.TrimSpace(os.Getenv("S3_SECRET_ACCESS_KEY"))
		cdnPublicURL := strings.TrimRight(strings.TrimSpace(os.Getenv("CDN_PUBLIC_URL")), "/")
		apiKey := strings.TrimSpace(os.Getenv("GRAFENE_CDN_KEY"))

		if endpoint == "" || region == "" || bucket == "" || accessKey == "" || secretKey == "" {
			initErr = errors.New("missing required S3 environment variables")
			return
		}
		if cdnPublicURL == "" {
			cdnPublicURL = "https://cdn.grafene.in"
		}

		cfg, err := config.LoadDefaultConfig(
			context.Background(),
			config.WithRegion(region),
			config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
		)
		if err != nil {
			initErr = err
			return
		}

		client := s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true // Required for Supabase Storage S3
		})

		instance = &service{
			client:       client,
			presign:      s3.NewPresignClient(client),
			bucket:       bucket,
			cdnPublicURL: cdnPublicURL,
			apiKey:       apiKey,
		}
	})
	return instance, initErr
}

// Handler is the main HTTP handler for both Vercel and local server.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/upload", handleUpload)
	mux.HandleFunc("/presign", handlePresign)
	mux.HandleFunc("/", handleObject)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Query().Get("path"); p != "" {
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			r.URL.Path = p
		}
		mux.ServeHTTP(w, r)
	})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"service": "grafene-cdn",
	})
}

func handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	svc, err := getService()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !authorize(r, svc.apiKey) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file too large (max 4MB) or invalid multipart form"})
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing 'file' field"})
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read file"})
		return
	}

	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil {
		contentType = mediaType
	}

	ext, ok := allowedMIMEs[contentType]
	if !ok {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported file type"})
		return
	}

	folder := sanitizeFolder(r.FormValue("folder"))
	key := folder + "/" + uuid.NewString() + ext

	_, err = svc.client.PutObject(r.Context(), &s3.PutObjectInput{
		Bucket:       aws.String(svc.bucket),
		Key:          aws.String(key),
		Body:         bytes.NewReader(data),
		ContentType:  aws.String(contentType),
		CacheControl: aws.String("public, max-age=31536000, immutable"),
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "storage upload failed"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]string{
		"key":         key,
		"contentType": contentType,
		"url":         svc.cdnPublicURL + "/" + key,
	})
}

func handlePresign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	svc, err := getService()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !authorize(r, svc.apiKey) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	var req struct {
		Folder      string `json:"folder"`
		ContentType string `json:"contentType"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}

	ext, ok := allowedMIMEs[req.ContentType]
	if !ok {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported contentType"})
		return
	}

	folder := sanitizeFolder(req.Folder)
	key := folder + "/" + uuid.NewString() + ext

	presigned, err := svc.presign.PresignPutObject(r.Context(), &s3.PutObjectInput{
		Bucket:       aws.String(svc.bucket),
		Key:          aws.String(key),
		ContentType:  aws.String(req.ContentType),
		CacheControl: aws.String("public, max-age=31536000, immutable"),
	}, s3.WithPresignExpires(60*time.Second))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to generate presigned URL"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"key":       key,
		"uploadUrl": presigned.URL,
		"url":       svc.cdnPublicURL + "/" + key,
	})
}

func handleObject(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if key == "" || key == "." || strings.Contains(key, "..") {
		http.NotFound(w, r)
		return
	}

	svc, err := getService()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "storage unavailable"})
		return
	}

	if r.Method == http.MethodDelete {
		if !authorize(r, svc.apiKey) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		_, err := svc.client.DeleteObject(r.Context(), &s3.DeleteObjectInput{
			Bucket: aws.String(svc.bucket),
			Key:    aws.String(key),
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to delete object"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted": true,
			"key":     key,
		})
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	out, err := svc.client.GetObject(r.Context(), &s3.GetObjectInput{
		Bucket: aws.String(svc.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer out.Body.Close()

	contentType := ""
	if out.ContentType != nil {
		contentType = *out.ContentType
	}

	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("CDN-Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Robots-Tag", "noindex")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if r.Method == http.MethodHead {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	reqW := parsePositiveInt(r.URL.Query().Get("w"), maxResizeDim)
	reqH := parsePositiveInt(r.URL.Query().Get("h"), maxResizeDim)
	quality := parseQuality(r.URL.Query().Get("q"))

	if (reqW > 0 || reqH > 0) && (contentType == "image/jpeg" || contentType == "image/png") {
		raw, err := io.ReadAll(out.Body)
		if err != nil {
			http.Error(w, "failed to read image", http.StatusBadGateway)
			return
		}
		if resized, outType, ok := resizeImage(raw, contentType, reqW, reqH, quality); ok {
			w.Header().Set("Content-Type", outType)
			w.Header().Set("Content-Length", strconv.Itoa(len(resized)))
			_, _ = w.Write(resized)
			return
		}
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write(raw)
		return
	}

	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	_, _ = io.Copy(w, out.Body)
}

func resizeImage(raw []byte, contentType string, targetW, targetH, quality int) ([]byte, string, bool) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", false
	}

	bounds := src.Bounds()
	origW := bounds.Dx()
	origH := bounds.Dy()
	if origW <= 0 || origH <= 0 {
		return nil, "", false
	}

	newW, newH := origW, origH
	if targetW > 0 && targetH > 0 {
		newW = targetW
		newH = targetH
	} else if targetW > 0 {
		newW = targetW
		newH = max(1, (origH*targetW)/origW)
	} else if targetH > 0 {
		newH = targetH
		newW = max(1, (origW*targetH)/origH)
	}

	// Avoid upscaling unnecessarily if requested dimensions exceed original
	if newW >= origW && newH >= origH {
		return nil, "", false
	}

	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, bounds, draw.Over, nil)

	var buf bytes.Buffer
	if contentType == "image/png" {
		if err := png.Encode(&buf, dst); err != nil {
			return nil, "", false
		}
		return buf.Bytes(), "image/png", true
	}

	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, "", false
	}
	return buf.Bytes(), "image/jpeg", true
}

func parsePositiveInt(val string, maxVal int) int {
	if val == "" {
		return 0
	}
	n, err := strconv.Atoi(val)
	if err != nil || n <= 0 {
		return 0
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func parseQuality(val string) int {
	if val == "" {
		return 85
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 10 {
		return 85
	}
	if n > 100 {
		return 100
	}
	return n
}

func authorize(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	token := strings.TrimSpace(r.Header.Get("X-Grafene-Key"))
	if token == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func sanitizeFolder(folder string) string {
	f := strings.Trim(strings.ToLower(strings.TrimSpace(folder)), "/")
	switch f {
	case "avatars", "events", "teams", "communities", "assets":
		return f
	default:
		return "assets"
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
