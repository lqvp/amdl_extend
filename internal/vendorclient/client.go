// Package vendorclient is the Go hub's structured client for the thin Python
// vendor adapter. It owns no catalogue policy itself.
package vendorclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"

	"github.com/lqvp/amdl_extend/internal/jobs"
)

type Client struct {
	baseURL   string
	http      *http.Client
	authToken string
}

func New(baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: httpClient}
}

// NewUnix returns a client for the adapter's private Unix socket. The host in
// the URL is a placeholder; the transport always dials socketPath.
func NewUnix(socketPath, authToken string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		baseURL:   "http://adapter",
		http:      &http.Client{Transport: transport},
		authToken: authToken,
	}
}

// WithToken returns a copy that sends the adapter bearer token on every request.
func (client *Client) WithToken(authToken string) *Client {
	copy := *client
	copy.authToken = authToken
	return &copy
}

type RipRequest struct {
	AdamID       string `json:"adam_id"`
	Title        string `json:"title"`
	AlbumName    string `json:"album_name"`
	ArtistName   string `json:"artist_name"`
	Codec        string `json:"codec"`
	Language     string `json:"language"`
	URL          string `json:"url"`
	Storefront   string `json:"storefront"`
	IsMusicVideo bool   `json:"is_music_video"`
	DurationMS   *int64 `json:"duration_ms"`
	Force        bool   `json:"force"`
}

func RipRequestForLeaf(leaf jobs.Leaf, force bool) RipRequest {
	return RipRequest{
		AdamID: leaf.AdamID, Title: leaf.Title, AlbumName: leaf.AlbumName, ArtistName: leaf.ArtistName,
		Codec: leaf.Codec, Language: leaf.Language, URL: leaf.URL, Storefront: leaf.Storefront,
		IsMusicVideo: leaf.IsMusicVideo, DurationMS: leaf.DurationMS, Force: force,
	}
}

type RipEvent struct {
	Type       string  `json:"type"`
	RipID      string  `json:"rip_id"`
	AdamID     string  `json:"adam_id"`
	BytesDone  int64   `json:"bytes_done"`
	BytesTotal int64   `json:"bytes_total"`
	Fraction   float64 `json:"fraction"`
	Status     string  `json:"status"`
	Error      string  `json:"error"`
}

// UnmarshalJSON preserves upstream's distinction between zero and unknown.
// Unknown totals/fractions are represented internally as -1/NaN because JSON
// itself cannot contain either sentinel.
func (event *RipEvent) UnmarshalJSON(data []byte) error {
	var wire struct {
		Type       string   `json:"type"`
		RipID      string   `json:"rip_id"`
		AdamID     string   `json:"adam_id"`
		BytesDone  int64    `json:"bytes_done"`
		BytesTotal *int64   `json:"bytes_total"`
		Fraction   *float64 `json:"fraction"`
		Status     string   `json:"status"`
		Error      string   `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	event.Type, event.RipID, event.AdamID = wire.Type, wire.RipID, wire.AdamID
	event.BytesDone, event.Status, event.Error = wire.BytesDone, wire.Status, wire.Error
	event.BytesTotal = -1
	if wire.BytesTotal != nil {
		event.BytesTotal = *wire.BytesTotal
	}
	event.Fraction = math.NaN()
	if wire.Fraction != nil {
		event.Fraction = *wire.Fraction
	}
	return nil
}

func (event RipEvent) HasBytesTotal() bool { return event.BytesTotal >= 0 }
func (event RipEvent) HasFraction() bool   { return !math.IsNaN(event.Fraction) }

type APIError struct {
	StatusCode int
	Detail     string
}

func (err APIError) Error() string {
	return fmt.Sprintf("vendor adapter answered %d: %s", err.StatusCode, err.Detail)
}

func (client *Client) authorize(request *http.Request) {
	if client.authToken != "" {
		request.Header.Set("Authorization", "Bearer "+client.authToken)
	}
}

func (client *Client) post(ctx context.Context, path string, payload any, result any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	client.authorize(request)
	response, err := client.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		detail := strings.TrimSpace(string(content))
		var envelope struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(content, &envelope) == nil && envelope.Detail != "" {
			detail = envelope.Detail
		}
		return APIError{StatusCode: response.StatusCode, Detail: detail}
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(content, result)
}

func (client *Client) get(ctx context.Context, path string, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+path, nil)
	if err != nil {
		return err
	}
	client.authorize(request)
	response, err := client.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return APIError{StatusCode: response.StatusCode, Detail: strings.TrimSpace(string(content))}
	}
	return json.Unmarshal(content, result)
}

func (client *Client) Catalog(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	var raw json.RawMessage
	err := client.post(ctx, "/v1/catalog/"+method, payload, &raw)
	return raw, err
}

func (client *Client) RealURL(ctx context.Context, url string) (string, error) {
	var result struct {
		URL string `json:"url"`
	}
	err := client.post(ctx, "/v1/catalog/real-url", map[string]string{"url": url}, &result)
	return result.URL, err
}

func (client *Client) StartRip(ctx context.Context, rip RipRequest) (string, error) {
	var result struct {
		RipID string `json:"rip_id"`
	}
	err := client.post(ctx, "/v1/rips", rip, &result)
	return result.RipID, err
}

func (client *Client) CancelRip(ctx context.Context, ripID string) error {
	var result struct {
		Cancelled bool `json:"cancelled"`
		Finished  bool `json:"finished"`
	}
	return client.post(ctx, "/v1/rips/"+ripID+"/cancel", map[string]any{}, &result)
}

func (client *Client) StreamKind(ctx context.Context, adamID string) (string, error) {
	var result struct {
		Kind string `json:"kind"`
	}
	err := client.get(ctx, "/v1/stream-kind/"+adamID, &result)
	return result.Kind, err
}

func (client *Client) Health(ctx context.Context) (map[string]any, error) {
	var result map[string]any
	err := client.get(ctx, "/health", &result)
	return result, err
}

func (client *Client) RenderSongFilename(ctx context.Context, rip RipRequest, trackNumber int) (string, error) {
	payload := struct {
		RipRequest
		TrackNumber int `json:"track_number"`
	}{RipRequest: rip, TrackNumber: trackNumber}
	var result struct {
		Filename string `json:"filename"`
	}
	err := client.post(ctx, "/v1/render-song-filename", payload, &result)
	return result.Filename, err
}

func (client *Client) Events(ctx context.Context, ripID string) (<-chan RipEvent, <-chan error, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+"/v1/rips/"+ripID+"/events", nil)
	if err != nil {
		return nil, nil, err
	}
	client.authorize(request)
	response, err := client.http.Do(request)
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		content, _ := io.ReadAll(response.Body)
		return nil, nil, APIError{StatusCode: response.StatusCode, Detail: strings.TrimSpace(string(content))}
	}
	events := make(chan RipEvent, 16)
	errs := make(chan error, 1)
	go func() {
		defer close(events)
		defer close(errs)
		defer response.Body.Close()
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var event RipEvent
			if err := json.Unmarshal(line, &event); err != nil {
				errs <- err
				return
			}
			select {
			case events <- event:
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			}
		}
		if err := scanner.Err(); err != nil {
			errs <- err
		}
	}()
	return events, errs, nil
}
