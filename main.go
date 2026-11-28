package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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

	if webhookURL == "" || bearerToken == "" {
		fmt.Fprintln(os.Stderr, "❌ Missing configuration. Please set WEBHOOK_URL and BEARER_TOKEN")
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
