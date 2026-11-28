package main

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const defaultMaxPerBatch = 10

// batchLimit: số Pokemon tối đa được thông báo (và reveal) mỗi lần kiểm tra.
// Đặt bằng biến môi trường MAX_PER_BATCH (1-10). Phần dư được để dành cho lần kiểm tra sau.
func batchLimit() int {
	if v := os.Getenv("MAX_PER_BATCH"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			if n > defaultMaxPerBatch {
				return defaultMaxPerBatch
			}
			return n
		}
	}
	return defaultMaxPerBatch
}

const defaultPayload = `{"background_only":false,"blacklist_forms":[],"blacklist_pokemon_ids":[],"blacklist_species_forms":[],"boosted":null,"center_lat":null,"center_lng":null,"cp_max":null,"cp_min":null,"forms":[],"gender":null,"iv_mode":"percent","iv_percent_max":null,"iv_percent_min":100,"level_max":null,"level_min":null,"location":null,"min_ttl":null,"pokemon_ids":[585,828,660,33,505,480,481,482,201,849],"pvp_include_pre_evolutions":true,"pvp_league":"great","pvp_min_cp":null,"pvp_mode":false,"pvp_top_rank":null,"radius_km":null,"raw_iv_atk":null,"raw_iv_def":null,"raw_iv_sta":null,"shiny_account":null,"shiny_only":false,"sizes":[],"sort":"DSP","species_forms":[],"weather_id":null}`

type Config struct {
	APIURL      string `json:"api_url"`
	IntervalMin int    `json:"interval_min"`
	IntervalMax int    `json:"interval_max"`
	// Nếu đặt (>0) thì dùng GIÂY và bỏ qua interval_min/interval_max (phút)
	IntervalMinSec int             `json:"interval_seconds_min"`
	IntervalMaxSec int             `json:"interval_seconds_max"`
	Payload        json.RawMessage `json:"payload"`
}

type PokemonResult struct {
	EncounterID    json.RawMessage `json:"encounter_id"`
	PokemonID      json.RawMessage `json:"pokemon_id"`
	PokemonName    string          `json:"pokemon_name"`
	Gender         string          `json:"gender"`
	CP             float64         `json:"cp"`
	Level          float64         `json:"level"`
	IVPercent      float64         `json:"iv_percent"`
	RawIV          string          `json:"raw_iv"`
	Location       string          `json:"location"`
	RevealCode     string          `json:"reveal_code"`
	WeatherBoosted bool            `json:"weather_boosted"`
	FastMove       string          `json:"fast_move"`
	ChargeMove     string          `json:"charge_move"`
	DespawnAt      string          `json:"despawn_at"`
	Lat            float64         `json:"lat"`
	Lng            float64         `json:"lng"`
}

type APIResponse struct {
	Results      []PokemonResult `json:"results"`
	TotalMatches int             `json:"total_matches"`
	Tier         string          `json:"tier"`
}

type DiscordWebhookPayload struct {
	Content string         `json:"content,omitempty"`
	Embeds  []DiscordEmbed `json:"embeds,omitempty"`
}

type DiscordEmbed struct {
	Title     string        `json:"title"`
	Color     int           `json:"color"`
	Thumbnail *DiscordImage `json:"thumbnail,omitempty"`
	Fields    []EmbedField  `json:"fields"`
	Footer    *EmbedFooter  `json:"footer,omitempty"`
}

type DiscordImage struct {
	URL string `json:"url"`
}

type EmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

type EmbedFooter struct {
	Text string `json:"text"`
}

var httpClient = &http.Client{
	Timeout: 30 * time.Second,
}

func loadEnvFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			v = strings.Trim(v, `"'`)
			if _, exists := os.LookupEnv(k); !exists {
				_ = os.Setenv(k, v)
			}
		}
	}
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

func rawToString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	s = strings.Trim(s, `"`)
	return s
}

func buildConfig() Config {
	cfg := Config{
		APIURL:      getEnv("API_URL", "https://coordinates-api.pokemongopro.com/search"),
		IntervalMin: 30,
		IntervalMax: 120,
		Payload:     json.RawMessage(defaultPayload),
	}

	configFile := os.Getenv("CONFIG_FILE")
	if configFile == "" {
		configFile = "config.json"
	}
	if data, err := os.ReadFile(configFile); err == nil {
		var wrapper struct {
			APIURL         string          `json:"api_url"`
			IntervalMin    int             `json:"interval_min"`
			IntervalMax    int             `json:"interval_max"`
			IntervalMinSec int             `json:"interval_seconds_min"`
			IntervalMaxSec int             `json:"interval_seconds_max"`
			Payload        json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &wrapper); err == nil && len(wrapper.Payload) > 0 {
			if wrapper.APIURL != "" {
				cfg.APIURL = wrapper.APIURL
			}
			if wrapper.IntervalMin > 0 {
				cfg.IntervalMin = wrapper.IntervalMin
			}
			if wrapper.IntervalMax > 0 {
				cfg.IntervalMax = wrapper.IntervalMax
			}
			if wrapper.IntervalMinSec > 0 {
				cfg.IntervalMinSec = wrapper.IntervalMinSec
			}
			if wrapper.IntervalMaxSec > 0 {
				cfg.IntervalMaxSec = wrapper.IntervalMaxSec
			}
			cfg.Payload = wrapper.Payload
		} else {
			// If config.json directly contains the payload object
			var testMap map[string]any
			if err := json.Unmarshal(data, &testMap); err == nil && len(testMap) > 0 {
				cfg.Payload = json.RawMessage(data)
			}
		}
	}

	// Environment variable overrides
	if v := os.Getenv("PAYLOAD_JSON"); v != "" {
		cfg.Payload = json.RawMessage(v)
	}
	if v := os.Getenv("INTERVAL_MIN"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.IntervalMin = n
		}
	}
	if v := os.Getenv("INTERVAL_MAX"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.IntervalMax = n
		}
	}
	if v := os.Getenv("INTERVAL_SEC_MIN"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.IntervalMinSec = n
		}
	}
	if v := os.Getenv("INTERVAL_SEC_MAX"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.IntervalMaxSec = n
		}
	}
	if v := os.Getenv("API_URL"); v != "" {
		cfg.APIURL = v
	}

	return cfg
}

func loadState(path string) map[string]bool {
	set := make(map[string]bool)
	data, err := os.ReadFile(path)
	if err != nil {
		return set
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err == nil {
		for _, id := range ids {
			set[id] = true
		}
	}
	return set
}

func saveState(path string, set map[string]bool) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// rateLimitError được trả về khi API trả 429; RetryAfter là thời gian API yêu cầu chờ.
type rateLimitError struct {
	RetryAfter time.Duration
	Body       string
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("API status 429 (rate limited, retry after %s): %s", e.RetryAfter, e.Body)
}

// parseRetryAfter đọc header Retry-After, hoặc {"detail":{"retry_after":N}} trong body (giây).
func parseRetryAfter(header string, body []byte) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	var b struct {
		Detail struct {
			RetryAfter float64 `json:"retry_after"`
		} `json:"detail"`
		RetryAfter float64 `json:"retry_after"`
	}
	if json.Unmarshal(body, &b) == nil {
		if b.Detail.RetryAfter > 0 {
			return time.Duration(b.Detail.RetryAfter * float64(time.Second))
		}
		if b.RetryAfter > 0 {
			return time.Duration(b.RetryAfter * float64(time.Second))
		}
	}
	return 0
}

func fetchPokemon(apiURL, bearerToken string, payload json.RawMessage) (*APIResponse, error) {
	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create request error: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,id;q=0.8")
	req.Header.Set("Origin", "https://pogocoordinates.com")
	req.Header.Set("Referer", "https://pogocoordinates.com/")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &rateLimitError{
				RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), respBody),
				Body:       string(respBody),
			}
		}
		return nil, fmt.Errorf("API status %d: %s", resp.StatusCode, string(respBody))
	}

	var result APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode error: %w", err)
	}

	return &result, nil
}

// revealBaseURL là endpoint "reveal" mà link Location trong embed trỏ tới.
var revealBaseURL = "https://coordinates-api.pokemongopro.com/reveal/"

type revealResponse struct {
	Coords string  `json:"coords"`
	Lat    float64 `json:"lat"`
	Lng    float64 `json:"lng"`
}

// fetchCoords gọi endpoint reveal và trả về "lat,lng".
// Khi thất bại: coords rỗng và reason mô tả lý do. Nếu là HTTP 429 thì rl != nil (kèm thời gian phải chờ).
func fetchCoords(revealCode, bearerToken string) (coords string, rl *rateLimitError, reason string) {
	if revealCode == "" {
		return "", nil, "API không trả reveal_code"
	}
	req, err := http.NewRequest(http.MethodGet, revealBaseURL+url.PathEscape(revealCode), nil)
	if err != nil {
		return "", nil, "lỗi tạo request"
	}
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Origin", "https://pogocoordinates.com")
	req.Header.Set("Referer", "https://pogocoordinates.com/")

	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "⚠️ Reveal error: %v\n", err)
		return "", nil, "lỗi mạng"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	snippet := string(body)
	if len(snippet) > 200 {
		snippet = snippet[:200]
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "⚠️ Reveal HTTP %d: %s\n", resp.StatusCode, snippet)
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", &rateLimitError{
				RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), body),
				Body:       snippet,
			}, "HTTP 429"
		}
		return "", nil, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}

	var r revealResponse
	if err := json.Unmarshal(body, &r); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️ Reveal phản hồi không đọc được: %s\n", snippet)
		return "", nil, "phản hồi lạ"
	}
	switch {
	case r.Coords != "":
		coords = r.Coords
	case r.Lat != 0 || r.Lng != 0:
		coords = fmt.Sprintf("%.6f,%.6f", r.Lat, r.Lng)
	default:
		fmt.Fprintf(os.Stderr, "⚠️ Reveal không có toạ độ trong phản hồi: %s\n", snippet)
		return "", nil, "phản hồi thiếu toạ độ"
	}
	fmt.Printf("📍 Reveal OK: %s\n", coords)
	return coords, nil, ""
}

// ---- Hàng đợi reveal -------------------------------------------------------
// Endpoint reveal có giới hạn riêng (khác với /search). Khi bị 429, tin nhắn vẫn được gửi NGAY
// (kèm placeholder), bot xếp con đó vào hàng đợi; hết thời gian chờ thì tự SỬA tin nhắn để điền toạ độ.

const revealPlaceholder = "⏳ Toạ độ đang chờ (API giới hạn tốc độ), sẽ tự cập nhật"

const (
	maxPendingReveals = 100
	pendingMaxAge     = 50 * time.Minute // Pokemon thường despawn trong ~1 giờ
)

type pendingReveal struct {
	MessageID  string
	RevealCode string
	AddedAt    time.Time
}

var (
	pendingReveals     []pendingReveal
	revealBlockedUntil time.Time
	revealSpacing      = time.Second // khoảng cách giữa hai lần reveal khi xử lý hàng đợi
)

func blockReveal(rl *rateLimitError) {
	wait := rl.RetryAfter
	if wait <= 0 {
		wait = time.Minute
	}
	if wait > 30*time.Minute {
		wait = 30 * time.Minute
	}
	revealBlockedUntil = time.Now().Add(wait + 3*time.Second)
	fmt.Printf("⏳ Reveal bị rate limit: tạm dừng reveal %s\n", wait.Round(time.Second))
}

// webhookEndpoint ghép thêm path/query vào URL webhook.
func webhookEndpoint(webhookURL, suffixPath string, query map[string]string) (string, error) {
	u, err := url.Parse(webhookURL)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimRight(u.Path, "/") + suffixPath
	q := u.Query()
	for k, v := range query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// postWebhook gửi tin nhắn (wait=true để Discord trả về ID tin nhắn, dùng cho việc sửa sau).
func postWebhook(webhookURL string, payload DiscordWebhookPayload) (messageID string, err error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint, err := webhookEndpoint(webhookURL, "", map[string]string{"wait": "true"})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("discord status %d: %s", resp.StatusCode, string(respBody))
	}
	var m struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(respBody, &m)
	return m.ID, nil
}

// editWebhookContent sửa phần nội dung chữ của một tin nhắn webhook đã gửi (giữ nguyên embed).
func editWebhookContent(webhookURL, messageID, content string) error {
	endpoint, err := webhookEndpoint(webhookURL, "/messages/"+url.PathEscape(messageID), nil)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"content": content})
	req, err := http.NewRequest(http.MethodPatch, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil // tin nhắn đã bị xóa, không cần sửa nữa
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("discord edit status %d", resp.StatusCode)
	}
	return nil
}

// processPendingReveals thử lấy toạ độ cho các tin nhắn đang chờ và điền vào bằng cách sửa tin nhắn.
func processPendingReveals(webhookURL, bearerToken string) {
	if len(pendingReveals) == 0 || time.Now().Before(revealBlockedUntil) {
		return
	}
	var keep []pendingReveal
	for i := 0; i < len(pendingReveals); i++ {
		pr := pendingReveals[i]
		if time.Since(pr.AddedAt) > pendingMaxAge {
			_ = editWebhookContent(webhookURL, pr.MessageID, "⚠️ Không lấy được toạ độ (quá thời gian chờ)")
			continue
		}
		coords, rl, reason := fetchCoords(pr.RevealCode, bearerToken)
		if rl != nil {
			blockReveal(rl)
			keep = append(keep, pendingReveals[i:]...)
			break
		}
		content := coords
		if coords == "" {
			content = "⚠️ Không lấy được toạ độ (" + reason + ")"
		}
		if err := editWebhookContent(webhookURL, pr.MessageID, content); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️ Không sửa được tin nhắn %s: %v\n", pr.MessageID, err)
		} else if coords != "" {
			fmt.Printf("✏️ Đã cập nhật toạ độ cho tin nhắn %s\n", pr.MessageID)
		}
		if revealSpacing > 0 {
			time.Sleep(revealSpacing)
		}
	}
	pendingReveals = keep
}

func parseDespawnTime(despawnStr string) *time.Time {
	if despawnStr == "" {
		return nil
	}

	formats := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}

	for _, f := range formats {
		if t, err := time.Parse(f, despawnStr); err == nil {
			return &t
		}
	}
	return nil
}

func buildCountdown(despawnStr string) string {
	t := parseDespawnTime(despawnStr)
	if t == nil {
		return "Unknown"
	}
	return fmt.Sprintf("<t:%d:R>", t.Unix())
}

func buildEmbed(p PokemonResult) DiscordEmbed {
	name := p.PokemonName
	if name == "" {
		name = "Unknown"
	}
	pokemonIDStr := rawToString(p.PokemonID)
	if pokemonIDStr == "" {
		pokemonIDStr = "?"
	}

	genderEmoji := ""
	if p.Gender == "Male" {
		genderEmoji = " ♂️"
	} else if p.Gender == "Female" {
		genderEmoji = " ♀️"
	}

	weatherEmoji := ""
	if p.WeatherBoosted {
		weatherEmoji = " ☀️"
	}

	color := 0x3498DB // Blue (normal)
	if p.IVPercent >= 90 {
		color = 0x00FF00 // Green (high IV)
	} else if p.IVPercent >= 80 {
		color = 0xFFAA00 // Orange (good IV)
	}

	revealURL := ""
	if p.RevealCode != "" {
		revealURL = "https://coordinates-api.pokemongopro.com/reveal/" + p.RevealCode
	} else {
		revealURL = "https://www.google.com/maps/search/?api=1&query=" + url.QueryEscape(p.Location)
	}

	imageURL := fmt.Sprintf("https://raw.githubusercontent.com/PokeAPI/sprites/master/sprites/pokemon/other/official-artwork/%s.png", pokemonIDStr)

	rawIV := p.RawIV
	if rawIV == "" {
		rawIV = "?/?/?"
	}

	fastMove := p.FastMove
	if fastMove == "" {
		fastMove = "Unknown"
	}
	chargeMove := p.ChargeMove
	if chargeMove == "" {
		chargeMove = "Unknown"
	}

	loc := p.Location
	if loc == "" {
		loc = "Unknown"
	}

	levelStr := fmt.Sprintf("%.1f", p.Level)
	if p.Level == math.Floor(p.Level) {
		levelStr = fmt.Sprintf("%.0f", p.Level)
	}
	cpStr := fmt.Sprintf("%.0f", p.CP)

	fields := []EmbedField{
		{Name: "IV", Value: fmt.Sprintf("**%.1f%%** (%s)", p.IVPercent, rawIV), Inline: true},
		{Name: "Level", Value: fmt.Sprintf("**%s**", levelStr), Inline: true},
		{Name: "CP", Value: fmt.Sprintf("**%s**", cpStr), Inline: true},
		{Name: "Moves", Value: fmt.Sprintf("%s / %s", fastMove, chargeMove), Inline: false},
		{Name: "Despawns", Value: buildCountdown(p.DespawnAt), Inline: false},
		{Name: "Location", Value: fmt.Sprintf("[%s](%s)", loc, revealURL), Inline: false},
	}

	return DiscordEmbed{
		Title: fmt.Sprintf("%s%s%s", name, genderEmoji, weatherEmoji),
		Color: color,
		Thumbnail: &DiscordImage{
			URL: imageURL,
		},
		Fields: fields,
		Footer: &EmbedFooter{
			Text: fmt.Sprintf("ID: %s", pokemonIDStr),
		},
	}
}

// sendDiscord gửi tối đa batchLimit() con đầu danh sách và trả về số con đã xử lý.
func sendDiscord(webhookURL, bearerToken string, pokemonList []PokemonResult) int {
	if len(pokemonList) == 0 {
		return 0
	}
	if botEnabled() {
		return sendViaBot(pokemonList)
	}

	limit := len(pokemonList)
	if max := batchLimit(); limit > max {
		limit = max
	}
	batch := pokemonList[:limit]

	revealOn := os.Getenv("REVEAL_COORDS") == "true"
	for _, p := range batch {
		content := ""
		queued := false
		if revealOn {
			switch {
			case p.RevealCode == "":
				content = "⚠️ Không lấy được toạ độ (API không trả reveal_code)"
			case time.Now().Before(revealBlockedUntil):
				// Đang trong thời gian bị chặn: gửi ngay, điền toạ độ sau
				content, queued = revealPlaceholder, true
			default:
				coords, rl, reason := fetchCoords(p.RevealCode, bearerToken)
				switch {
				case coords != "":
					content = coords
				case rl != nil:
					blockReveal(rl)
					content, queued = revealPlaceholder, true
				default:
					content = "⚠️ Không lấy được toạ độ (" + reason + ")"
				}
			}
		}

		// Toạ độ là text thuần nằm riêng trong nội dung tin nhắn (không có ký tự định dạng),
		// nên nhấn giữ tin nhắn -> "Sao chép văn bản" sẽ copy đúng "lat,lng".
		id, err := postWebhook(webhookURL, DiscordWebhookPayload{
			Content: content,
			Embeds:  []DiscordEmbed{buildEmbed(p)},
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Discord webhook error for %s: %v\n", p.PokemonName, err)
			continue
		}
		if queued && id != "" && len(pendingReveals) < maxPendingReveals {
			pendingReveals = append(pendingReveals, pendingReveal{MessageID: id, RevealCode: p.RevealCode, AddedAt: time.Now()})
		}

		name := p.PokemonName
		if name == "" {
			name = "Unknown"
		}
		fmt.Printf("✅ Notified: %s (#%s) at %s\n", name, rawToString(p.PokemonID), p.Location)
	}

	return limit
}

func checkOnce(cfg Config, webhookURL, bearerToken, stateFile string) (retryAfter time.Duration) {
	fmt.Printf("🔍 Checking Pokemon API at %s\n", time.Now().Format("2006-01-02 15:04:05"))

	data, err := fetchPokemon(cfg.APIURL, bearerToken, cfg.Payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ API error: %v\n", err)
		var rl *rateLimitError
		if errors.As(err, &rl) {
			if rl.RetryAfter <= 0 {
				return time.Minute // API không nói rõ => chờ mặc định 1 phút
			}
			return rl.RetryAfter
		}
		return 0
	}

	tier := data.Tier
	if tier == "" {
		tier = "unknown"
	}
	fmt.Printf("📊 Tier: %s | Matches: %d | Results: %d\n", tier, data.TotalMatches, len(data.Results))

	if len(data.Results) == 0 {
		fmt.Println("✅ No Pokemon found")
		return 0
	}

	notified := loadState(stateFile)
	var newPokemon []PokemonResult
	var newUIDs []string

	for _, p := range data.Results {
		uid := rawToString(p.EncounterID)
		if uid == "" {
			uid = fmt.Sprintf("%s_%.6f_%.6f", rawToString(p.PokemonID), p.Lat, p.Lng)
		}

		if !notified[uid] {
			newPokemon = append(newPokemon, p)
			newUIDs = append(newUIDs, uid)
		}
	}

	if len(newPokemon) > 0 {
		sent := sendDiscord(webhookURL, bearerToken, newPokemon)
		// Chỉ đánh dấu những con ĐÃ gửi; phần còn lại sẽ được gửi ở lần kiểm tra sau
		for _, uid := range newUIDs[:sent] {
			notified[uid] = true
		}
		if err := saveState(stateFile, notified); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️ Failed to save state: %v\n", err)
		}
		fmt.Printf("✅ %d new Pokemon detected, %d notified, %d deferred to next check\n",
			len(newPokemon), sent, len(newPokemon)-sent)
	} else {
		fmt.Println("ℹ️  All Pokemon already notified")
	}
	return 0
}

func getRandomInterval(cfg Config) time.Duration {
	// Chế độ GIÂY: dùng khi interval_seconds_min/max (hoặc INTERVAL_SEC_MIN/MAX) được đặt
	if cfg.IntervalMinSec > 0 || cfg.IntervalMaxSec > 0 {
		minS, maxS := cfg.IntervalMinSec, cfg.IntervalMaxSec
		if minS <= 0 {
			minS = maxS
		}
		if maxS <= 0 {
			maxS = minS
		}
		if maxS < minS {
			minS, maxS = maxS, minS
		}
		secs := minS
		if maxS > minS {
			secs = minS + rand.Intn(maxS-minS+1)
		}
		return time.Duration(secs) * time.Second
	}

	minMin := cfg.IntervalMin
	maxMin := cfg.IntervalMax
	if minMin <= 0 {
		minMin = 10
	}
	if maxMin < minMin {
		minMin, maxMin = maxMin, minMin
	}

	diff := maxMin - minMin
	var minutes int
	if diff == 0 {
		minutes = minMin
	} else {
		minutes = minMin + rand.Intn(diff+1)
	}
	return time.Duration(minutes) * time.Minute
}

func main() {
	envFile := getEnv("ENV_FILE", ".env")
	loadEnvFile(envFile)

	stateFile := getEnv("STATE_FILE", "data/.state.json")
	if _, err := os.Stat("data"); os.IsNotExist(err) && stateFile == "data/.state.json" {
		if _, err := os.Stat(".state.json"); err == nil {
			stateFile = ".state.json"
		}
	}

	if len(os.Args) > 1 && os.Args[1] == "--config" {
		fmt.Printf("📝 Env file: %s\n", envFile)
		fmt.Printf("📝 State file: %s\n", stateFile)
		return
	}

	runOnce := false
	for _, arg := range os.Args[1:] {
		if arg == "--once" {
			runOnce = true
			break
		}
	}

	webhookURL := os.Getenv("WEBHOOK_URL")
	bearerToken := os.Getenv("BEARER_TOKEN")

	if (webhookURL == "" && !botEnabled()) || bearerToken == "" {
		fmt.Fprintln(os.Stderr, "❌ Missing configuration. Please set BEARER_TOKEN and either WEBHOOK_URL or DISCORD_BOT_TOKEN + DISCORD_CHANNEL_ID")
		fmt.Fprintf(os.Stderr, "   Edit %s (see .env.example for reference)\n", envFile)
		os.Exit(1)
	}

	cfg := buildConfig()

	if runOnce {
		checkOnce(cfg, webhookURL, bearerToken, stateFile)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Println("🔄 Starting continuous monitoring (Ctrl+C to stop)")
	if botEnabled() {
		coordsCache.load(filepath.Join(filepath.Dir(stateFile), "reveals.json"))
		go runGateway(ctx, os.Getenv("DISCORD_BOT_TOKEN"), bearerToken)
	}

	// floor: khoảng chờ tối thiểu tự học được. Mỗi lần bị 429 sẽ nhân đôi (tối đa maxFloor)
	// để bot tự giãn nhịp tới mức API chấp nhận.
	const maxFloor = 10 * time.Minute
	const maxWait = 30 * time.Minute
	var floor time.Duration

	for {
		// Reload config dynamically so edits to config.json or environment take effect immediately
		currentCfg := buildConfig()
		retryAfter := checkOnce(currentCfg, webhookURL, bearerToken, stateFile)
		processPendingReveals(webhookURL, bearerToken)

		interval := getRandomInterval(currentCfg)
		if retryAfter > 0 {
			if floor < interval {
				floor = interval
			}
			floor *= 2
			if floor > maxFloor {
				floor = maxFloor
			}
			// Chờ đúng thời gian API yêu cầu (+ vài giây dự phòng), và không ít hơn floor mới
			wait := retryAfter + 3*time.Second + time.Duration(rand.Intn(5))*time.Second
			if wait < floor {
				wait = floor
			}
			if wait > maxWait {
				wait = maxWait
			}
			interval = wait
			fmt.Printf("⏳ Bị rate limit: chờ %s, các lần sau cách nhau tối thiểu %s\n",
				interval.Round(time.Second), floor.Round(time.Second))
		} else if interval < floor {
			interval = floor
		}
		fmt.Printf("--- Next check in %s ---\n", interval.Round(time.Second))

		select {
		case <-ctx.Done():
			fmt.Println("\n👋 Stopped by user")
			return
		case <-time.After(interval):
		}
	}
}

// ============================================================================
// CHẾ ĐỘ DISCORD BOT: gửi tin có nút "Hiện toạ độ" + lắng nghe nút qua Gateway
// ============================================================================
// Bật khi có cả DISCORD_BOT_TOKEN và DISCORD_CHANNEL_ID. Không dùng thư viện ngoài:
// WebSocket (Gateway) được cài tối thiểu bằng thư viện chuẩn.

var (
	discordAPIBase = "https://discord.com/api/v10"
	gatewayURL     = "wss://gateway.discord.gg/?v=10&encoding=json"
)

const revealButtonPrefix = "rv:" // custom_id của nút = "rv:" + reveal_code (tối đa 100 ký tự)

func botEnabled() bool {
	return os.Getenv("DISCORD_BOT_TOKEN") != "" && os.Getenv("DISCORD_CHANNEL_ID") != ""
}

// discordRequest gọi REST API của Discord; tự chờ rồi thử lại khi bị 429.
// token rỗng = không gửi header Authorization (các endpoint interaction dùng token trong URL).
func discordRequest(method, endpoint, token string, payload any) (int, []byte, error) {
	var body []byte
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = b
	}
	for attempt := 0; ; attempt++ {
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, endpoint, rdr)
		if err != nil {
			return 0, nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bot "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("User-Agent", "DiscordBot (pokemon-monitor, 1.0)")

		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests && attempt < 2 {
			wait := parseRetryAfter(resp.Header.Get("Retry-After"), data)
			if wait <= 0 {
				wait = time.Second
			}
			if wait > 10*time.Second {
				wait = 10 * time.Second
			}
			time.Sleep(wait)
			continue
		}
		return resp.StatusCode, data, nil
	}
}

// sendBotMessage đăng embed vào kênh, kèm nút "Hiện toạ độ" (nếu có reveal_code).
func sendBotMessage(p PokemonResult) error {
	payload := map[string]any{"embeds": []DiscordEmbed{buildEmbed(p)}}
	if cid := revealButtonPrefix + p.RevealCode; p.RevealCode != "" && len(cid) <= 100 {
		payload["components"] = []any{map[string]any{
			"type": 1,
			"components": []any{map[string]any{
				"type":      2,
				"style":     1,
				"label":     "Hiện toạ độ",
				"emoji":     map[string]any{"name": "📍"},
				"custom_id": cid,
			}},
		}}
	}
	endpoint := discordAPIBase + "/channels/" + url.PathEscape(os.Getenv("DISCORD_CHANNEL_ID")) + "/messages"
	status, body, err := discordRequest(http.MethodPost, endpoint, os.Getenv("DISCORD_BOT_TOKEN"), payload)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("discord status %d: %s", status, string(body))
	}
	return nil
}

// sendViaBot gửi tối đa batchLimit() con; trả về số con đã xử lý.
func sendViaBot(pokemonList []PokemonResult) int {
	limit := len(pokemonList)
	if max := batchLimit(); limit > max {
		limit = max
	}
	for _, p := range pokemonList[:limit] {
		name := p.PokemonName
		if name == "" {
			name = "Unknown"
		}
		if err := sendBotMessage(p); err != nil {
			fmt.Fprintf(os.Stderr, "❌ Discord bot error for %s: %v\n", name, err)
			continue
		}
		fmt.Printf("✅ Notified: %s (#%s) at %s\n", name, rawToString(p.PokemonID), p.Location)
	}
	return limit
}

// ---- Cache toạ độ (giữ qua các lượt chạy nhờ nằm trong thư mục data/) --------

type revealStore struct {
	mu   sync.Mutex
	m    map[string]string
	path string
}

var coordsCache = &revealStore{m: map[string]string{}}

func (c *revealStore) load(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path = path
	if data, err := os.ReadFile(path); err == nil {
		m := map[string]string{}
		if json.Unmarshal(data, &m) == nil {
			c.m = m
		}
	}
}

func (c *revealStore) get(code string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[code]
	return v, ok
}

func (c *revealStore) set(code, coords string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= 2000 {
		c.m = map[string]string{}
	}
	c.m[code] = coords
	if c.path == "" {
		return
	}
	if dir := filepath.Dir(c.path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	if data, err := json.Marshal(c.m); err == nil {
		_ = os.WriteFile(c.path, data, 0644)
	}
}

var revealCallMu sync.Mutex // gọi reveal lần lượt: tránh gọi trùng và tránh dồn dập

// revealBlockedRemaining: thời gian còn lại của lệnh chặn reveal (0 nếu không bị chặn).
func revealBlockedRemaining() time.Duration {
	revealCallMu.Lock()
	defer revealCallMu.Unlock()
	return time.Until(revealBlockedUntil)
}

// ---- Xử lý bấm nút -----------------------------------------------------------

type interactionCreate struct {
	ID            string `json:"id"`
	ApplicationID string `json:"application_id"`
	Token         string `json:"token"`
	Type          int    `json:"type"`
	Data          struct {
		CustomID string `json:"custom_id"`
	} `json:"data"`
}

func handleRevealClick(it interactionCreate, bearerToken string) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "❌ Lỗi xử lý nút: %v\n", r)
		}
	}()
	code := strings.TrimPrefix(it.Data.CustomID, revealButtonPrefix)

	// 1) Phải phản hồi trong 3 giây: báo "đang xử lý" dạng ephemeral (chỉ người bấm thấy)
	callback := fmt.Sprintf("%s/interactions/%s/%s/callback", discordAPIBase, it.ID, it.Token)
	status, body, err := discordRequest(http.MethodPost, callback, "", map[string]any{
		"type": 5,
		"data": map[string]any{"flags": 64},
	})
	if err != nil || status < 200 || status >= 300 {
		fmt.Fprintf(os.Stderr, "⚠️ Không phản hồi được nút (status %d, err %v): %s\n", status, err, string(body))
		return
	}

	// 2) Điền kết quả vào tin phản hồi
	followup := fmt.Sprintf("%s/webhooks/%s/%s/messages/@original", discordAPIBase, it.ApplicationID, it.Token)
	reply := func(content, coords string) {
		payload := map[string]any{"content": content}
		if coords != "" {
			payload["components"] = []any{map[string]any{
				"type": 1,
				"components": []any{map[string]any{
					"type":  2,
					"style": 5,
					"label": "Mở Google Maps",
					"url":   "https://www.google.com/maps?q=" + url.QueryEscape(coords),
				}},
			}}
		}
		if st, b, err := discordRequest(http.MethodPatch, followup, "", payload); err != nil || st < 200 || st >= 300 {
			fmt.Fprintf(os.Stderr, "⚠️ Không gửi được toạ độ (status %d, err %v): %s\n", st, err, string(b))
		}
	}

	revealCallMu.Lock()
	if c, ok := coordsCache.get(code); ok {
		revealCallMu.Unlock()
		reply(c, c)
		return
	}
	if wait := time.Until(revealBlockedUntil); wait > 0 {
		revealCallMu.Unlock()
		reply(fmt.Sprintf("⏳ API đang giới hạn lượt lấy toạ độ. Thử lại sau khoảng %s.", wait.Round(time.Second)), "")
		return
	}
	coords, rl, reason := fetchCoords(code, bearerToken)
	if rl != nil {
		wait := rl.RetryAfter
		if wait <= 0 {
			wait = time.Minute
		}
		if wait > 30*time.Minute {
			wait = 30 * time.Minute
		}
		revealBlockedUntil = time.Now().Add(wait + 3*time.Second)
		fmt.Printf("⏳ Reveal bị rate limit: tạm dừng reveal %s\n", wait.Round(time.Second))
	}
	revealCallMu.Unlock()

	switch {
	case coords != "":
		coordsCache.set(code, coords)
		reply(coords, coords)
	case rl != nil:
		reply(fmt.Sprintf("⏳ API đang giới hạn lượt lấy toạ độ. Thử lại sau khoảng %s.", revealBlockedRemaining().Round(time.Second)), "")
	default:
		reply("⚠️ Không lấy được toạ độ ("+reason+"). Thử bấm lại sau ít phút.", "")
	}
}

// ---- WebSocket tối thiểu (RFC 6455) ------------------------------------------

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

type wsCloseError struct {
	Code   int
	Reason string
}

func (e *wsCloseError) Error() string {
	return fmt.Sprintf("websocket đóng (mã %d): %s", e.Code, e.Reason)
}

func wsDial(rawURL string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if u.Scheme == "wss" {
		conn, err = tls.DialWithDialer(&d, "tcp", host, &tls.Config{ServerName: u.Hostname()})
	} else {
		conn, err = d.Dial("tcp", host)
	}
	if err != nil {
		return nil, err
	}

	keyRaw := make([]byte, 16)
	if _, err := crand.Read(keyRaw); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyRaw)
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"

	conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("websocket handshake thất bại: HTTP %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		conn.Close()
		return nil, errors.New("websocket handshake: Sec-WebSocket-Accept sai")
	}
	conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

func (w *wsConn) close() { w.conn.Close() }

// writeFrame gửi 1 frame (client bắt buộc phải mask).
func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	hdr := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		hdr = append(hdr, l[:]...)
	}
	mask := make([]byte, 4)
	if _, err := crand.Read(mask); err != nil {
		return err
	}
	hdr = append(hdr, mask...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	w.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if _, err := w.conn.Write(append(hdr, masked...)); err != nil {
		return err
	}
	return nil
}

func (w *wsConn) writeText(b []byte) error { return w.writeFrame(0x1, b) }

// readMessage đọc 1 tin nhắn hoàn chỉnh; tự trả lời ping và trả *wsCloseError khi server đóng.
func (w *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		switch length {
		case 126:
			var l [2]byte
			if _, err := io.ReadFull(w.br, l[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(l[:]))
		case 127:
			var l [8]byte
			if _, err := io.ReadFull(w.br, l[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(l[:])
		}
		if length > 16<<20 {
			return nil, errors.New("websocket frame quá lớn")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8: // close
			ce := &wsCloseError{Code: 1005}
			if len(payload) >= 2 {
				ce.Code = int(binary.BigEndian.Uint16(payload[:2]))
				ce.Reason = string(payload[2:])
			}
			_ = w.writeFrame(0x8, payload)
			return nil, ce
		case 0x9: // ping
			_ = w.writeFrame(0xA, payload)
		case 0xA: // pong
		case 0x0, 0x1, 0x2:
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		}
	}
}

// ---- Discord Gateway -----------------------------------------------------------

type gatewayState struct {
	sessionID string
	resumeURL string
	seq       atomic.Int64
}

func (g *gatewayState) reset() {
	g.sessionID, g.resumeURL = "", ""
	g.seq.Store(0)
}

type gatewayPayload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
	S  *int64          `json:"s"`
	T  string          `json:"t"`
}

// runGateway giữ kết nối Gateway cho tới khi ctx bị hủy (tự kết nối lại, có backoff).
func runGateway(ctx context.Context, botToken, bearerToken string) {
	st := &gatewayState{}
	backoff := time.Second
	for ctx.Err() == nil {
		connected, err := gatewaySession(ctx, st, botToken, bearerToken)
		if ctx.Err() != nil {
			return
		}
		var ce *wsCloseError
		if errors.As(err, &ce) {
			switch ce.Code {
			case 4004:
				fmt.Fprintln(os.Stderr, "❌ DISCORD_BOT_TOKEN sai (4004). Dừng bot Discord.")
				return
			case 4010, 4011, 4012, 4013, 4014:
				fmt.Fprintf(os.Stderr, "❌ Gateway từ chối (mã %d: %s). Dừng bot Discord.\n", ce.Code, ce.Reason)
				return
			case 4007, 4009:
				st.reset()
			}
		}
		if connected {
			backoff = time.Second
		}
		fmt.Fprintf(os.Stderr, "⚠️ Gateway ngắt kết nối: %v (kết nối lại sau %s)\n", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

// gatewaySession chạy một phiên kết nối. connected=true nếu đã vào được trạng thái sẵn sàng.
func gatewaySession(ctx context.Context, st *gatewayState, botToken, bearerToken string) (connected bool, err error) {
	endpoint := gatewayURL
	resuming := st.sessionID != ""
	if resuming && st.resumeURL != "" {
		endpoint = st.resumeURL + "/?v=10&encoding=json"
	}
	ws, err := wsDial(endpoint)
	if err != nil {
		return false, err
	}
	defer ws.close()

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { <-sessCtx.Done(); ws.close() }()

	// HELLO
	ws.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	raw, err := ws.readMessage()
	if err != nil {
		return false, err
	}
	var hello gatewayPayload
	if err := json.Unmarshal(raw, &hello); err != nil || hello.Op != 10 {
		return false, fmt.Errorf("gateway: không nhận được HELLO")
	}
	var hd struct {
		HeartbeatInterval float64 `json:"heartbeat_interval"`
	}
	_ = json.Unmarshal(hello.D, &hd)
	interval := time.Duration(hd.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		interval = 40 * time.Second
	}

	sendJSON := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return ws.writeText(b)
	}
	sendHeartbeat := func() error {
		var d any
		if s := st.seq.Load(); s > 0 {
			d = s
		}
		return sendJSON(map[string]any{"op": 1, "d": d})
	}

	// Heartbeat
	var acked atomic.Bool
	acked.Store(true)
	go func() {
		timer := time.NewTimer(time.Duration(rand.Float64() * float64(interval)))
		defer timer.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-timer.C:
				if !acked.Load() {
					fmt.Fprintln(os.Stderr, "⚠️ Gateway không phản hồi heartbeat, kết nối lại")
					ws.close()
					return
				}
				acked.Store(false)
				if err := sendHeartbeat(); err != nil {
					ws.close()
					return
				}
				timer.Reset(interval)
			}
		}
	}()

	// IDENTIFY hoặc RESUME
	if resuming {
		err = sendJSON(map[string]any{"op": 6, "d": map[string]any{
			"token": botToken, "session_id": st.sessionID, "seq": st.seq.Load(),
		}})
	} else {
		err = sendJSON(map[string]any{"op": 2, "d": map[string]any{
			"token":   botToken,
			"intents": 0, // interaction không cần intent nào
			"properties": map[string]string{
				"os": "linux", "browser": "pokemon-monitor", "device": "pokemon-monitor",
			},
		}})
	}
	if err != nil {
		return false, err
	}

	for {
		ws.conn.SetReadDeadline(time.Now().Add(interval*2 + 15*time.Second))
		raw, err := ws.readMessage()
		if err != nil {
			if ctx.Err() != nil {
				return connected, ctx.Err()
			}
			return connected, err
		}
		var p gatewayPayload
		if json.Unmarshal(raw, &p) != nil {
			continue
		}
		if p.S != nil {
			st.seq.Store(*p.S)
		}
		switch p.Op {
		case 0:
			switch p.T {
			case "READY":
				var rd struct {
					SessionID        string `json:"session_id"`
					ResumeGatewayURL string `json:"resume_gateway_url"`
				}
				_ = json.Unmarshal(p.D, &rd)
				st.sessionID, st.resumeURL = rd.SessionID, rd.ResumeGatewayURL
				connected = true
				fmt.Println("🤖 Bot Discord đã kết nối Gateway, sẵn sàng nhận lượt bấm nút")
			case "RESUMED":
				connected = true
				fmt.Println("🤖 Bot Discord đã nối lại phiên Gateway")
			case "INTERACTION_CREATE":
				var it interactionCreate
				if json.Unmarshal(p.D, &it) == nil && it.Type == 3 && strings.HasPrefix(it.Data.CustomID, revealButtonPrefix) {
					go handleRevealClick(it, bearerToken)
				}
			}
		case 1: // server yêu cầu heartbeat ngay
			_ = sendHeartbeat()
		case 7: // server yêu cầu kết nối lại
			return connected, errors.New("gateway yêu cầu kết nối lại")
		case 9: // phiên không hợp lệ
			if string(p.D) != "true" {
				st.reset()
			}
			return connected, errors.New("gateway: phiên không hợp lệ")
		case 11:
			acked.Store(true)
		}
	}
}
