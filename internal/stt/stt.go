// Package stt transcribes chat voice messages through an OpenAI-Whisper
// compatible endpoint (OpenAI, Groq, or any compatible server). It uses only
// the standard library: multipart upload in, JSON transcript out.
package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

const (
	// DefaultBaseURL is the OpenAI API root; Groq uses
	// https://api.groq.com/openai/v1 with model whisper-large-v3.
	DefaultBaseURL = "https://api.openai.com/v1"
	// DefaultModel is the OpenAI transcription model.
	DefaultModel = "whisper-1"
	// DefaultTimeout bounds one transcription request.
	DefaultTimeout = 90 * time.Second
	// MaxAudioBytes rejects oversized uploads at the client boundary.
	MaxAudioBytes = 20 * 1024 * 1024
	// maxErrorBody bounds how much of a failing response is reported.
	maxErrorBody = 512
)

// Transcriber turns one audio attachment into text.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, mimeType string) (string, error)
}

// Config configures the HTTP client.
type Config struct {
	// BaseURL is the API root (https://api.openai.com/v1) or the full
	// /audio/transcriptions endpoint.
	BaseURL string
	// APIKey is sent as a Bearer token.
	APIKey string
	// Model defaults to whisper-1.
	Model string
	// Language is an optional ISO-639-1 hint (e.g. "zh").
	Language string
	// Timeout defaults to DefaultTimeout.
	Timeout time.Duration
}

// Client implements Transcriber over an OpenAI-compatible endpoint.
type Client struct {
	endpoint string
	apiKey   string
	model    string
	language string
	http     *http.Client
}

// New validates cfg and builds a client.
func New(cfg Config) (*Client, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("stt: invalid base_url %q", cfg.BaseURL)
	}
	endpoint := strings.TrimRight(base, "/")
	if !strings.HasSuffix(endpoint, "/audio/transcriptions") {
		endpoint += "/audio/transcriptions"
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("stt: API key is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultModel
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		endpoint: endpoint,
		apiKey:   apiKey,
		model:    model,
		language: strings.TrimSpace(cfg.Language),
		http:     &http.Client{Timeout: timeout},
	}, nil
}

// Transcribe uploads audio and returns the trimmed transcript.
func (c *Client) Transcribe(ctx context.Context, audio []byte, mimeType string) (string, error) {
	if len(audio) == 0 {
		return "", errors.New("stt: empty audio")
	}
	if len(audio) > MaxAudioBytes {
		return "", fmt.Errorf("stt: audio exceeds %d bytes", MaxAudioBytes)
	}
	mimeType = normalizeMIME(mimeType)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := createFilePart(writer, "file", "audio"+audioExtension(mimeType), mimeType)
	if err != nil {
		return "", fmt.Errorf("stt: build upload: %w", err)
	}
	if _, err := part.Write(audio); err != nil {
		return "", fmt.Errorf("stt: build upload: %w", err)
	}
	if err := writer.WriteField("model", c.model); err != nil {
		return "", fmt.Errorf("stt: build upload: %w", err)
	}
	if c.language != "" {
		if err := writer.WriteField("language", c.language); err != nil {
			return "", fmt.Errorf("stt: build upload: %w", err)
		}
	}
	if err := writer.WriteField("response_format", "json"); err != nil {
		return "", fmt.Errorf("stt: build upload: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("stt: build upload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, &body)
	if err != nil {
		return "", fmt.Errorf("stt: build request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("stt: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("stt: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		detail := redact.Redact(string(data))
		if len(detail) > maxErrorBody {
			detail = detail[:maxErrorBody]
		}
		return "", fmt.Errorf("stt: transcription failed: status %d: %s", resp.StatusCode, strings.TrimSpace(detail))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("stt: decode response: %w", err)
	}
	text := strings.TrimSpace(out.Text)
	if text == "" {
		return "", errors.New("stt: empty transcript")
	}
	return text, nil
}

func createFilePart(writer *multipart.Writer, field, filename, mimeType string) (io.Writer, error) {
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	if mimeType != "" {
		header.Set("Content-Type", mimeType)
	}
	return writer.CreatePart(header)
}

// normalizeMIME strips parameters and defaults to audio/ogg.
func normalizeMIME(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	if mimeType == "" {
		return "audio/ogg"
	}
	return mimeType
}

// audioExtension maps a MIME type to a filename extension Whisper recognizes.
func audioExtension(mimeType string) string {
	switch mimeType {
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return ".m4a"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/webm":
		return ".webm"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/amr":
		return ".amr"
	default:
		return ".ogg"
	}
}
