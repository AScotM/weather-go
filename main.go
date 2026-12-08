package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultHTTPTimeout    = 15 * time.Second
	defaultCacheTTL       = 3600 * time.Second
	defaultRequestDelay   = 500 * time.Millisecond
	defaultMaxCacheSize   = 50 * 1024 * 1024
	defaultRetryAttempts  = 2
	defaultGeocodeTimeout = 10 * time.Second
	defaultCacheDir       = ".weather_cache"
	defaultCleanupTimeout = 5 * time.Second
)

type WeatherData struct {
	Temperature   float64
	FeelsLike     float64
	Humidity      float64
	Pressure      float64
	WindSpeed     float64
	WindDirection float64
	Description   string
	Source        string
	City          string
}

type Coordinates struct {
	Latitude  float64
	Longitude float64
	City      string
}

type WeatherAPIConfig struct {
	Timeout       time.Duration
	RetryAttempts int
	CacheTTL      time.Duration
	RequestDelay  time.Duration
	MaxCacheSize  int64
}

type WeatherProvider interface {
	GetWeather(ctx context.Context) (*WeatherData, error)
	Name() string
}

type FreeWeatherAPI struct {
	City          string
	Latitude      float64
	Longitude     float64
	EnableCache   bool
	Config        WeatherAPIConfig
	WeatherAPIKey string
	CacheDir      string
	Client        *http.Client
	providers     []WeatherProvider
	cacheSize     int64
	cacheMu       sync.Mutex
	metrics       *Metrics
	logger        *log.Logger
	cleanupCancel context.CancelFunc
}

type Metrics struct {
	mu        sync.RWMutex
	requests  map[string]int
	errors    map[string]int
	cacheHits map[string]int
	cacheMiss map[string]int
	startTime time.Time
}

type MetricsSummary struct {
	Uptime        string
	Requests      map[string]int
	Errors        map[string]int
	CacheHits     map[string]int
	CacheMisses   map[string]int
	TotalRequests int
	TotalErrors   int
}

type OpenMeteoProvider struct {
	api      *FreeWeatherAPI
	codes    map[int]string
	timezone string
}

type WeatherAPIProvider struct {
	api *FreeWeatherAPI
}

type WttrInProvider struct {
	api *FreeWeatherAPI
}

type OpenMeteoResponse struct {
	Current struct {
		Temperature2M       float64 `json:"temperature_2m"`
		RelativeHumidity2M  float64 `json:"relative_humidity_2m"`
		ApparentTemperature float64 `json:"apparent_temperature"`
		WeatherCode         int     `json:"weather_code"`
		PressureMSL         float64 `json:"pressure_msl"`
		WindSpeed10M        float64 `json:"wind_speed_10m"`
		WindDirection10M    float64 `json:"wind_direction_10m"`
	} `json:"current"`
}

type WeatherAPIResponse struct {
	Current struct {
		TempC      float64 `json:"temp_c"`
		FeelsLikeC float64 `json:"feelslike_c"`
		Humidity   float64 `json:"humidity"`
		PressureMB float64 `json:"pressure_mb"`
		WindKPH    float64 `json:"wind_kph"`
		WindDegree float64 `json:"wind_degree"`
		Condition  struct {
			Text string `json:"text"`
		} `json:"condition"`
	} `json:"current"`
}

type WttrInResponse struct {
	CurrentCondition []struct {
		TempC         string `json:"temp_C"`
		FeelsLikeC    string `json:"FeelsLikeC"`
		Humidity      string `json:"humidity"`
		Pressure      string `json:"pressure"`
		WindspeedKmph string `json:"windspeedKmph"`
		WinddirDegree string `json:"winddirDegree"`
		WeatherDesc   []struct {
			Value string `json:"value"`
		} `json:"weatherDesc"`
	} `json:"current_condition"`
}

type NominatimResponse []struct {
	Lat         string `json:"lat"`
	Lon         string `json:"lon"`
	DisplayName string `json:"display_name"`
}

func NewMetrics() *Metrics {
	return &Metrics{
		requests:  make(map[string]int),
		errors:    make(map[string]int),
		cacheHits: make(map[string]int),
		cacheMiss: make(map[string]int),
		startTime: time.Now(),
	}
}

func (m *Metrics) IncrementRequests(provider string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[provider]++
}

func (m *Metrics) IncrementErrors(provider string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errors[provider]++
}

func (m *Metrics) IncrementCacheHits(provider string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheHits[provider]++
}

func (m *Metrics) IncrementCacheMiss(provider string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheMiss[provider]++
}

func copyIntMap(src map[string]int) map[string]int {
	dst := make(map[string]int, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (m *Metrics) GetSummary() MetricsSummary {
	m.mu.RLock()
	defer m.mu.RUnlock()

	totalRequests := 0
	totalErrors := 0

	for _, count := range m.requests {
		totalRequests += count
	}

	for _, count := range m.errors {
		totalErrors += count
	}

	return MetricsSummary{
		Uptime:        time.Since(m.startTime).String(),
		Requests:      copyIntMap(m.requests),
		Errors:        copyIntMap(m.errors),
		CacheHits:     copyIntMap(m.cacheHits),
		CacheMisses:   copyIntMap(m.cacheMiss),
		TotalRequests: totalRequests,
		TotalErrors:   totalErrors,
	}
}

func NewOpenMeteoProvider(api *FreeWeatherAPI, timezone string) *OpenMeteoProvider {
	codes := map[int]string{
		0:  "Clear sky",
		1:  "Mainly clear",
		2:  "Partly cloudy",
		3:  "Overcast",
		45: "Fog",
		48: "Depositing rime fog",
		51: "Light drizzle",
		53: "Moderate drizzle",
		55: "Dense drizzle",
		56: "Light freezing drizzle",
		57: "Dense freezing drizzle",
		61: "Slight rain",
		63: "Moderate rain",
		65: "Heavy rain",
		66: "Light freezing rain",
		67: "Heavy freezing rain",
		71: "Slight snow fall",
		73: "Moderate snow fall",
		75: "Heavy snow fall",
		77: "Snow grains",
		80: "Slight rain showers",
		81: "Moderate rain showers",
		82: "Violent rain showers",
		85: "Slight snow showers",
		86: "Heavy snow showers",
		95: "Thunderstorm",
		96: "Thunderstorm with slight hail",
		99: "Thunderstorm with heavy hail",
	}

	return &OpenMeteoProvider{
		api:      api,
		codes:    codes,
		timezone: timezone,
	}
}

func (p *OpenMeteoProvider) Name() string {
	return "Open-Meteo"
}

func (p *OpenMeteoProvider) GetWeather(ctx context.Context) (*WeatherData, error) {
	p.api.metrics.IncrementRequests(p.Name())

	apiURL := "https://api.open-meteo.com/v1/forecast"
	params := map[string]string{
		"latitude":        strconv.FormatFloat(p.api.Latitude, 'f', 6, 64),
		"longitude":       strconv.FormatFloat(p.api.Longitude, 'f', 6, 64),
		"current":         "temperature_2m,relative_humidity_2m,apparent_temperature,weather_code,pressure_msl,wind_speed_10m,wind_direction_10m",
		"timezone":        p.timezone,
		"wind_speed_unit": "ms",
	}

	data, err := p.api.makeRequest(ctx, apiURL, params, p.Name())
	if err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, err
	}

	valid := false
	defer func() {
		if !valid && p.api.EnableCache {
			_ = os.Remove(filepath.Join(p.api.CacheDir, p.api.getCacheKey(apiURL, params, p.Name())))
		}
	}()
	if err := requireCurrentFields(data, "temperature_2m", "relative_humidity_2m", "apparent_temperature", "weather_code", "pressure_msl", "wind_speed_10m", "wind_direction_10m"); err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, err
	}
	var result OpenMeteoResponse
	if err := json.Unmarshal(data, &result); err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("failed to parse Open-Meteo response: %w", err)
	}

	description := p.codes[result.Current.WeatherCode]
	if description == "" {
		description = "Unknown"
	}

	weatherData := &WeatherData{
		Temperature:   result.Current.Temperature2M,
		FeelsLike:     result.Current.ApparentTemperature,
		Humidity:      result.Current.RelativeHumidity2M,
		Pressure:      result.Current.PressureMSL,
		WindSpeed:     result.Current.WindSpeed10M,
		WindDirection: result.Current.WindDirection10M,
		Description:   description,
		Source:        p.Name(),
		City:          p.api.City,
	}

	if !p.api.validateWeatherData(*weatherData) {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("invalid weather data from Open-Meteo")
	}

	valid = true
	if p.api.EnableCache {
		if err := p.api.cacheResponse(apiURL, params, p.Name(), data); err != nil {
			p.api.logger.Printf("cache write failed: %v", err)
		}
	}
	return weatherData, nil
}

func NewWeatherAPIProvider(api *FreeWeatherAPI) *WeatherAPIProvider {
	return &WeatherAPIProvider{api: api}
}

func (p *WeatherAPIProvider) Name() string {
	return "WeatherAPI"
}

func (p *WeatherAPIProvider) GetWeather(ctx context.Context) (*WeatherData, error) {
	p.api.metrics.IncrementRequests(p.Name())

	if p.api.WeatherAPIKey == "" {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("WeatherAPI key not configured")
	}

	apiURL := "https://api.weatherapi.com/v1/current.json"
	params := map[string]string{
		"key": p.api.WeatherAPIKey,
		"q":   fmt.Sprintf("%.6f,%.6f", p.api.Latitude, p.api.Longitude),
		"aqi": "no",
	}

	data, err := p.api.makeRequest(ctx, apiURL, params, p.Name())
	if err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, err
	}

	valid := false
	defer func() {
		if !valid && p.api.EnableCache {
			_ = os.Remove(filepath.Join(p.api.CacheDir, p.api.getCacheKey(apiURL, params, p.Name())))
		}
	}()
	if err := requireCurrentFields(data, "temp_c", "feelslike_c", "humidity", "pressure_mb", "wind_kph", "wind_degree"); err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, err
	}
	var result WeatherAPIResponse
	if err := json.Unmarshal(data, &result); err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("failed to parse WeatherAPI response: %w", err)
	}

	description := result.Current.Condition.Text
	if description == "" {
		description = "Unknown"
	}

	weatherData := &WeatherData{
		Temperature:   result.Current.TempC,
		FeelsLike:     result.Current.FeelsLikeC,
		Humidity:      result.Current.Humidity,
		Pressure:      result.Current.PressureMB,
		WindSpeed:     result.Current.WindKPH * 0.277778,
		WindDirection: result.Current.WindDegree,
		Description:   description,
		Source:        p.Name(),
		City:          p.api.City,
	}

	if !p.api.validateWeatherData(*weatherData) {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("invalid weather data from WeatherAPI")
	}

	valid = true
	if p.api.EnableCache {
		if err := p.api.cacheResponse(apiURL, params, p.Name(), data); err != nil {
			p.api.logger.Printf("cache write failed: %v", err)
		}
	}
	return weatherData, nil
}

func NewWttrInProvider(api *FreeWeatherAPI) *WttrInProvider {
	return &WttrInProvider{api: api}
}

func (p *WttrInProvider) Name() string {
	return "wttr.in"
}

func parseStringFloat(value string) float64 {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return math.NaN()
	}
	return parsed
}

func (p *WttrInProvider) GetWeather(ctx context.Context) (*WeatherData, error) {
	p.api.metrics.IncrementRequests(p.Name())

	encodedCity := url.PathEscape(fmt.Sprintf("%.6f,%.6f", p.api.Latitude, p.api.Longitude))
	apiURL := fmt.Sprintf("https://wttr.in/%s", encodedCity)
	params := map[string]string{
		"format": "j1",
	}

	data, err := p.api.makeRequest(ctx, apiURL, params, p.Name())
	if err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, err
	}

	valid := false
	defer func() {
		if !valid && p.api.EnableCache {
			_ = os.Remove(filepath.Join(p.api.CacheDir, p.api.getCacheKey(apiURL, params, p.Name())))
		}
	}()
	var result WttrInResponse
	if err := json.Unmarshal(data, &result); err != nil {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("failed to parse wttr.in response: %w", err)
	}

	if len(result.CurrentCondition) == 0 {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("invalid response format from wttr.in")
	}

	current := result.CurrentCondition[0]
	description := "Unknown"
	if len(current.WeatherDesc) > 0 && current.WeatherDesc[0].Value != "" {
		description = current.WeatherDesc[0].Value
	}

	weatherData := &WeatherData{
		Temperature:   parseStringFloat(current.TempC),
		FeelsLike:     parseStringFloat(current.FeelsLikeC),
		Humidity:      parseStringFloat(current.Humidity),
		Pressure:      parseStringFloat(current.Pressure),
		WindSpeed:     parseStringFloat(current.WindspeedKmph) * 0.277778,
		WindDirection: parseStringFloat(current.WinddirDegree),
		Description:   description,
		Source:        p.Name(),
		City:          p.api.City,
	}

	if !p.api.validateWeatherData(*weatherData) {
		p.api.metrics.IncrementErrors(p.Name())
		return nil, fmt.Errorf("invalid weather data from wttr.in")
	}

	valid = true
	if p.api.EnableCache {
		if err := p.api.cacheResponse(apiURL, params, p.Name(), data); err != nil {
			p.api.logger.Printf("cache write failed: %v", err)
		}
	}
	return weatherData, nil
}

func NewFreeWeatherAPI(city string, lat, lon float64, enableCache bool, logger *log.Logger) *FreeWeatherAPI {
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags)
	}

	apiKey := os.Getenv("WEATHERAPI_KEY")
	if apiKey == "" {
		logger.Println("WeatherAPI key not found in environment. WeatherAPI provider will be disabled.")
	}

	cacheDir := defaultCacheDir
	if enableCache {
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			logger.Printf("Warning: Failed to create cache directory: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())

	api := &FreeWeatherAPI{
		City:          city,
		Latitude:      lat,
		Longitude:     lon,
		EnableCache:   enableCache,
		CacheDir:      cacheDir,
		WeatherAPIKey: apiKey,
		Client: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
		Config: WeatherAPIConfig{
			Timeout:       defaultHTTPTimeout,
			RetryAttempts: defaultRetryAttempts,
			CacheTTL:      defaultCacheTTL,
			RequestDelay:  defaultRequestDelay,
			MaxCacheSize:  defaultMaxCacheSize,
		},
		metrics:       NewMetrics(),
		logger:        logger,
		cleanupCancel: cancel,
	}

	api.AddProvider(NewOpenMeteoProvider(api, "auto"))
	if api.WeatherAPIKey != "" {
		api.AddProvider(NewWeatherAPIProvider(api))
	}
	api.AddProvider(NewWttrInProvider(api))

	if enableCache {
		go api.startCacheCleanup(ctx)
	}

	return api
}

func (w *FreeWeatherAPI) startCacheCleanup(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanupCtx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
			if err := w.CleanOldCache(cleanupCtx); err != nil {
				w.logger.Printf("Error cleaning cache: %v", err)
			}
			cancel()
		}
	}
}

func (w *FreeWeatherAPI) AddProvider(p WeatherProvider) {
	w.providers = append(w.providers, p)
}

func sortedParamKeys(params map[string]string) []string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (w *FreeWeatherAPI) getCacheKey(requestURL string, params map[string]string, provider string) string {
	u, err := url.Parse(requestURL)
	if err != nil {
		u = &url.URL{Host: "unknown", Path: requestURL}
	}

	var builder strings.Builder
	builder.WriteString("cache|")
	builder.WriteString(u.Scheme)
	builder.WriteString("|")
	builder.WriteString(u.Host)
	builder.WriteString("|")
	builder.WriteString(u.Path)
	builder.WriteString("|")
	builder.WriteString(provider)

	for _, k := range sortedParamKeys(params) {
		lowerKey := strings.ToLower(k)
		if lowerKey == "key" || lowerKey == "api_key" || lowerKey == "apikey" {
			continue
		}
		builder.WriteString("|")
		builder.WriteString(k)
		builder.WriteString("=")
		builder.WriteString(params[k])
	}

	hash := sha256.Sum256([]byte(builder.String()))
	return fmt.Sprintf("%x.json", hash[:16])
}

func (w *FreeWeatherAPI) updateCacheSizeLocked() {
	var total int64
	files, err := filepath.Glob(filepath.Join(w.CacheDir, "*.json"))
	if err != nil {
		return
	}

	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			total += info.Size()
		}
	}
	w.cacheSize = total
}

func (w *FreeWeatherAPI) updateCacheSize() {
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	w.updateCacheSizeLocked()
}

func (w *FreeWeatherAPI) enforceCacheLimitLocked() error {
	if w.cacheSize <= w.Config.MaxCacheSize {
		return nil
	}

	files, err := filepath.Glob(filepath.Join(w.CacheDir, "*.json"))
	if err != nil {
		return err
	}

	type fileInfo struct {
		path    string
		modTime time.Time
		size    int64
	}

	fileInfos := make([]fileInfo, 0, len(files))
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		fileInfos = append(fileInfos, fileInfo{
			path:    file,
			modTime: info.ModTime(),
			size:    info.Size(),
		})
	}

	sort.Slice(fileInfos, func(i, j int) bool {
		return fileInfos[i].modTime.Before(fileInfos[j].modTime)
	})

	for w.cacheSize > w.Config.MaxCacheSize && len(fileInfos) > 0 {
		oldest := fileInfos[0]
		if err := os.Remove(oldest.path); err == nil {
			w.cacheSize -= oldest.size
			w.logger.Printf("Removed old cache file: %s", oldest.path)
		}
		fileInfos = fileInfos[1:]
	}

	return nil
}

func (w *FreeWeatherAPI) cacheResponse(requestURL string, params map[string]string, provider string, data []byte) error {
	if !w.EnableCache {
		return nil
	}

	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()

	cacheKey := w.getCacheKey(requestURL, params, provider)
	cacheFile := filepath.Join(w.CacheDir, cacheKey)
	if _, err := os.Stat(cacheFile); err == nil {
		return nil
	}
	temp, err := os.CreateTemp(w.CacheDir, ".weather-*")
	if err != nil {
		return err
	}
	tempFile := temp.Name()
	defer os.Remove(tempFile)
	_, err = temp.Write(data)
	closeErr := temp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}

	if err := os.Rename(tempFile, cacheFile); err != nil {
		_ = os.Remove(tempFile)
		return fmt.Errorf("failed to rename cache file: %w", err)
	}

	w.updateCacheSizeLocked()
	if err := w.enforceCacheLimitLocked(); err != nil {
		w.logger.Printf("Error enforcing cache limit: %v", err)
	}

	return nil
}

func (w *FreeWeatherAPI) loadCachedResponse(ctx context.Context, requestURL string, params map[string]string, provider string) ([]byte, error) {
	if !w.EnableCache {
		return nil, fmt.Errorf("cache disabled")
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	cacheKey := w.getCacheKey(requestURL, params, provider)
	cacheFile := filepath.Join(w.CacheDir, cacheKey)

	info, err := os.Stat(cacheFile)
	if err != nil {
		w.metrics.IncrementCacheMiss(provider)
		return nil, err
	}

	if time.Since(info.ModTime()) > w.Config.CacheTTL {
		_ = os.Remove(cacheFile)
		w.updateCacheSize()
		w.metrics.IncrementCacheMiss(provider)
		return nil, fmt.Errorf("cache expired")
	}

	data, err := readLimitedFile(cacheFile)
	if err != nil {
		w.metrics.IncrementCacheMiss(provider)
		return nil, err
	}

	w.metrics.IncrementCacheHits(provider)
	return data, nil
}

func (w *FreeWeatherAPI) CleanOldCache(ctx context.Context) error {
	if !w.EnableCache {
		return nil
	}

	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()

	var filesRemoved int

	files, err := filepath.Glob(filepath.Join(w.CacheDir, "*.json"))
	if err != nil {
		return err
	}

	for _, path := range files {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		info, err := os.Stat(path)
		if err != nil {
			continue
		}

		if time.Since(info.ModTime()) > w.Config.CacheTTL {
			if removeErr := os.Remove(path); removeErr == nil {
				filesRemoved++
			}
		}
	}

	w.updateCacheSizeLocked()

	if filesRemoved > 0 {
		w.logger.Printf("Cleaned up %d expired cache files", filesRemoved)
	}

	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if d <= 0 {
		return nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *FreeWeatherAPI) makeRequest(ctx context.Context, requestURL string, params map[string]string, provider string) ([]byte, error) {
	if w.EnableCache {
		if data, err := w.loadCachedResponse(ctx, requestURL, params, provider); err == nil && data != nil {
			return data, nil
		}
	}

	var lastErr error

	for attempt := 0; attempt <= w.Config.RetryAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}

		req.Header.Set("User-Agent", "WeatherApp/1.0")
		req.Header.Set("Accept", "application/json")

		q := req.URL.Query()
		for key, value := range params {
			q.Set(key, value)
		}
		req.URL.RawQuery = q.Encode()

		resp, err := w.Client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("request failed (%T)", err)
			if attempt == w.Config.RetryAttempts {
				break
			}
			if sleepErr := sleepWithContext(ctx, time.Duration(attempt+1)*time.Second); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		data, readErr := readLimited(resp.Body)
		closeErr := resp.Body.Close()

		if readErr != nil {
			lastErr = fmt.Errorf("failed to read response: %w", readErr)
			if attempt == w.Config.RetryAttempts {
				break
			}
			if sleepErr := sleepWithContext(ctx, time.Duration(attempt+1)*time.Second); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		if closeErr != nil {
			lastErr = fmt.Errorf("failed to close response body: %w", closeErr)
			if attempt == w.Config.RetryAttempts {
				break
			}
			if sleepErr := sleepWithContext(ctx, time.Duration(attempt+1)*time.Second); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode != 429 && resp.StatusCode != 408 && resp.StatusCode < 500 {
				return nil, lastErr
			}
			if attempt == w.Config.RetryAttempts {
				break
			}
			if sleepErr := sleepWithContext(ctx, time.Duration(attempt+1)*time.Second); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		return data, nil
	}

	return nil, fmt.Errorf("after %d attempts: %w", w.Config.RetryAttempts+1, lastErr)
}

func (w *FreeWeatherAPI) validateWeatherData(data WeatherData) bool {
	for _, v := range []float64{data.Temperature, data.FeelsLike, data.Humidity, data.Pressure, data.WindSpeed, data.WindDirection} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	if data.Temperature < -100 || data.Temperature > 100 {
		return false
	}
	if data.FeelsLike < -120 || data.FeelsLike > 100 {
		return false
	}
	if data.Humidity < 0 || data.Humidity > 100 {
		return false
	}
	if data.Pressure < 800 || data.Pressure > 1100 {
		return false
	}
	if data.WindSpeed < 0 || data.WindSpeed > 150 {
		return false
	}
	if data.WindDirection < 0 || data.WindDirection > 360 {
		return false
	}
	if strings.TrimSpace(data.Description) == "" || strings.TrimSpace(data.Source) == "" || strings.TrimSpace(data.City) == "" {
		return false
	}
	return true
}

func (w *FreeWeatherAPI) GetAllWeatherData() map[string]*WeatherData {
	return w.collect(context.Background())
}
func (w *FreeWeatherAPI) collect(parent context.Context) map[string]*WeatherData {
	results := make(map[string]*WeatherData)

	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var mu sync.Mutex

	providerSet := make(map[string]bool)
	for _, provider := range w.providers {
		if providerSet[provider.Name()] {
			continue
		}
		providerSet[provider.Name()] = true

		wg.Add(1)
		go func(p WeatherProvider) {
			defer wg.Done()

			if err := sleepWithContext(ctx, w.Config.RequestDelay); err != nil && w.Config.RequestDelay > 0 {
				return
			}

			data, err := p.GetWeather(ctx)
			if err != nil {
				w.logger.Printf("Error from %s: %v", p.Name(), err)
				return
			}

			mu.Lock()
			results[p.Name()] = data
			mu.Unlock()
		}(provider)
	}

	wg.Wait()
	return results
}

func (w *FreeWeatherAPI) GetMetrics() MetricsSummary {
	return w.metrics.GetSummary()
}

func (w *FreeWeatherAPI) Close() error {
	if w.cleanupCancel != nil {
		w.cleanupCancel()
	}
	return nil
}

func getCoordinatesFromCity(ctx context.Context, city string) (*Coordinates, error) {
	client := &http.Client{Timeout: defaultGeocodeTimeout}

	apiURL := fmt.Sprintf("https://nominatim.openstreetmap.org/search?q=%s&format=json&limit=1", url.QueryEscape(city))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create geocoding request: %w", err)
	}

	req.Header.Set("User-Agent", "WeatherApp/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("geocoding request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("geocoding API returned HTTP %d", resp.StatusCode)
	}

	data, err := readLimited(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read geocoding response: %w", err)
	}

	var results NominatimResponse
	if err := json.Unmarshal(data, &results); err != nil {
		return nil, fmt.Errorf("failed to parse geocoding response: %w", err)
	}

	if len(results) == 0 {
		return nil, fmt.Errorf("no coordinates found for city: %s", city)
	}

	lat, err := strconv.ParseFloat(results[0].Lat, 64)
	if err != nil {
		return nil, fmt.Errorf("failed to parse latitude: %w", err)
	}

	lon, err := strconv.ParseFloat(results[0].Lon, 64)
	if err != nil {
		return nil, fmt.Errorf("failed to parse longitude: %w", err)
	}

	displayName := strings.TrimSpace(results[0].DisplayName)
	if displayName == "" {
		displayName = city
	}

	return &Coordinates{
		Latitude:  lat,
		Longitude: lon,
		City:      displayName,
	}, nil
}

func clearScreen() {
	if terminalColor() {
		fmt.Print("\033[H\033[2J")
	}
}

func printHeader() {
	clearScreen()
	fmt.Println(paint("38;5;110", "◈ WEATHER-GO / ATMOSPHERIC OBSERVATORY"))
	fmt.Println("Real-time weather data from multiple sources")
	fmt.Println()
}

func readLine(prompt string) string {
	fmt.Print(prompt)
	reader := inputReader
	line, err := reader.ReadString('\n')
	if err == io.EOF && len(line) == 0 {
		os.Exit(0)
	}
	if err != nil && err != io.EOF {
		return ""
	}
	return strings.TrimSpace(line)
}

func waitForEnter() {
	fmt.Print("Press Enter to continue...")
	_, _ = inputReader.ReadString('\n')
}

func getUserInput(prompt string) string {
	return readLine(prompt)
}

func getYesNoInput(prompt string) bool {
	for {
		input := strings.ToLower(getUserInput(prompt + " (y/n): "))
		if input == "y" || input == "yes" {
			return true
		}
		if input == "n" || input == "no" {
			return false
		}
		fmt.Println("Please enter y or n.")
	}
}

func displayWeatherData(results map[string]*WeatherData, city string) {
	if len(results) == 0 {
		fmt.Println("No weather data could be retrieved")
		fmt.Println()
		fmt.Println("Possible issues:")
		fmt.Println("  Check internet connection")
		fmt.Println("  Verify city name")
		fmt.Println("  APIs might be temporarily unavailable")
		fmt.Println()
		return
	}

	fmt.Printf("Weather for %s\n", city)
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	var totalTemp float64
	var validSources int

	names := make([]string, 0, len(results))
	for name := range results {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, source := range names {
		data := results[source]
		fmt.Printf("%s:\n", paint("38;5;110", source))
		fmt.Printf("  Temperature: %.1f°C\n", data.Temperature)
		fmt.Printf("  Feels like: %.1f°C\n", data.FeelsLike)
		fmt.Printf("  Conditions: %s\n", data.Description)
		fmt.Printf("  Humidity: %.0f%%\n", data.Humidity)
		fmt.Printf("  Pressure: %.0f hPa\n", data.Pressure)
		fmt.Printf("  Wind Speed: %.1f m/s\n", data.WindSpeed)
		fmt.Printf("  Wind Direction: %.0f°\n", data.WindDirection)
		fmt.Println()
		fmt.Println(strings.Repeat("-", 40))
		fmt.Println()

		totalTemp += data.Temperature
		validSources++
	}

	if validSources > 0 {
		avgTemp := totalTemp / float64(validSources)
		fmt.Println("Summary")
		fmt.Println(strings.Repeat("-", 47))
		fmt.Printf("Average Temperature: %.1f°C\n", avgTemp)
		fmt.Printf("Sources: %d successful\n", validSources)
		fmt.Printf("Last updated: %s\n", time.Now().Format("2006-01-02 15:04:05"))
		fmt.Println()
	}
}

func displayRawData(results map[string]*WeatherData, city string) {
	fmt.Println("Raw Data View")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	fmt.Printf("%s REPORT\n", city)
	fmt.Println(strings.Repeat("=", 40))
	fmt.Printf("Generated: %s\n\n", time.Now().Format("2006-01-02 15:04:05"))

	var totalTemp float64
	var validSources int

	names := make([]string, 0, len(results))
	for name := range results {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, source := range names {
		data := results[source]
		fmt.Printf("%s:\n", paint("38;5;110", source))
		fmt.Printf("  Temperature: %.1f°C\n", data.Temperature)
		fmt.Printf("  Feels like: %.1f°C\n", data.FeelsLike)
		fmt.Printf("  Conditions: %s\n", data.Description)
		fmt.Printf("  Humidity: %.0f%%\n", data.Humidity)
		fmt.Printf("  Pressure: %.0f hPa\n", data.Pressure)
		fmt.Printf("  Wind: %.1f m/s at %.0f°\n", data.WindSpeed, data.WindDirection)
		fmt.Println()

		totalTemp += data.Temperature
		validSources++
	}

	if validSources > 0 {
		avgTemp := totalTemp / float64(validSources)
		fmt.Printf("Average Temperature: %.1f°C\n", avgTemp)
	}
	fmt.Printf("Successful sources: %d\n", validSources)
	fmt.Println()
}

func displayMetrics(api *FreeWeatherAPI) {
	metrics := api.GetMetrics()

	fmt.Println("Metrics Dashboard")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	fmt.Printf("Uptime: %s\n", metrics.Uptime)
	fmt.Printf("Total Requests: %d\n", metrics.TotalRequests)
	fmt.Printf("Total Errors: %d\n", metrics.TotalErrors)
	fmt.Println()

	fmt.Println("Requests by Provider:")
	requestNames := make([]string, 0, len(metrics.Requests))
	for provider := range metrics.Requests {
		requestNames = append(requestNames, provider)
	}
	sort.Strings(requestNames)

	for _, provider := range requestNames {
		fmt.Printf("  %s: %d\n", provider, metrics.Requests[provider])
	}
	fmt.Println()

	fmt.Println("Errors by Provider:")
	errorNames := make([]string, 0, len(metrics.Errors))
	for provider := range metrics.Errors {
		errorNames = append(errorNames, provider)
	}
	sort.Strings(errorNames)

	for _, provider := range errorNames {
		fmt.Printf("  %s: %d\n", provider, metrics.Errors[provider])
	}
	fmt.Println()

	fmt.Println("Cache Performance:")
	allProvidersMap := make(map[string]struct{})
	for provider := range metrics.Requests {
		allProvidersMap[provider] = struct{}{}
	}
	for provider := range metrics.CacheHits {
		allProvidersMap[provider] = struct{}{}
	}
	for provider := range metrics.CacheMisses {
		allProvidersMap[provider] = struct{}{}
	}

	allProviders := make([]string, 0, len(allProvidersMap))
	for provider := range allProvidersMap {
		allProviders = append(allProviders, provider)
	}
	sort.Strings(allProviders)

	for _, provider := range allProviders {
		hits := metrics.CacheHits[provider]
		misses := metrics.CacheMisses[provider]
		total := hits + misses
		if total > 0 {
			hitRate := float64(hits) / float64(total) * 100
			fmt.Printf("  %s: %d hits, %d misses (%.1f%% hit rate)\n", provider, hits, misses, hitRate)
		} else {
			fmt.Printf("  %s: no cache activity\n", provider)
		}
	}
	fmt.Println()
}

func clearCache() {
	printHeader()

	cacheDir := defaultCacheDir
	if err := clearOwnedCache(cacheDir); err != nil {
		fmt.Printf("Error clearing cache: %v\n", err)
	} else {
		fmt.Println("Cache cleared successfully.")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			fmt.Printf("Warning: Could not recreate cache directory: %v\n", err)
		}
	}

	waitForEnter()
}

func fetchWeatherInteractive() {
	printHeader()

	fmt.Println("FETCH WEATHER BY CITY")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	city := getUserInput("Enter city name (e.g., London, New York, Tokyo): ")
	if city == "" {
		fmt.Println("City name cannot be empty.")
		waitForEnter()
		return
	}

	fmt.Printf("\nLooking up coordinates for %s...\n", city)

	ctx, cancel := context.WithTimeout(context.Background(), defaultGeocodeTimeout)
	defer cancel()

	coords, err := getCoordinatesFromCity(ctx, city)
	if err != nil {
		fmt.Printf("Error: Could not find coordinates for '%s'\n", city)
		fmt.Println("Please check the city name and try again.")
		waitForEnter()
		return
	}

	fmt.Printf("Found: %s (%.4f, %.4f)\n", coords.City, coords.Latitude, coords.Longitude)
	fmt.Println()

	enableCache := getYesNoInput("Enable caching for faster results")

	fmt.Println("\nFetching weather data...")
	logger := log.New(os.Stderr, "WEATHER: ", log.LstdFlags)
	api := NewFreeWeatherAPI(coords.City, coords.Latitude, coords.Longitude, enableCache, logger)
	defer api.Close()

	results := api.GetAllWeatherData()

	printHeader()
	displayWeatherData(results, coords.City)
	waitForEnter()
}

func fetchWeatherWithCoordinates() {
	printHeader()

	fmt.Println("FETCH WEATHER WITH COORDINATES")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	city := getUserInput("Enter city name: ")
	if city == "" {
		fmt.Println("City name cannot be empty.")
		waitForEnter()
		return
	}

	latStr := getUserInput("Enter latitude (e.g., 51.5074 for London): ")
	lat, err := strconv.ParseFloat(latStr, 64)
	if err != nil || math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		fmt.Println("Invalid latitude. Please enter a valid number.")
		waitForEnter()
		return
	}

	lonStr := getUserInput("Enter longitude (e.g., -0.1278 for London): ")
	lon, err := strconv.ParseFloat(lonStr, 64)
	if err != nil || math.IsNaN(lon) || math.IsInf(lon, 0) || lon < -180 || lon > 180 {
		fmt.Println("Invalid longitude. Please enter a valid number.")
		waitForEnter()
		return
	}

	enableCache := getYesNoInput("Enable caching for faster results")

	fmt.Println("\nFetching weather data...")
	logger := log.New(os.Stderr, "WEATHER: ", log.LstdFlags)
	api := NewFreeWeatherAPI(city, lat, lon, enableCache, logger)
	defer api.Close()

	results := api.GetAllWeatherData()

	printHeader()
	displayWeatherData(results, city)
	waitForEnter()
}

func viewRawData() {
	printHeader()

	fmt.Println("VIEW RAW DATA")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	city := getUserInput("Enter city name to view raw data: ")
	if city == "" {
		fmt.Println("City name cannot be empty.")
		waitForEnter()
		return
	}

	fmt.Printf("\nLooking up coordinates for %s...\n", city)

	ctx, cancel := context.WithTimeout(context.Background(), defaultGeocodeTimeout)
	defer cancel()

	coords, err := getCoordinatesFromCity(ctx, city)
	if err != nil {
		fmt.Printf("Error: Could not find coordinates for '%s'\n", city)
		fmt.Println("Please check the city name and try again.")
		waitForEnter()
		return
	}

	fmt.Printf("Found: %s (%.4f, %.4f)\n", coords.City, coords.Latitude, coords.Longitude)
	fmt.Println()

	fmt.Println("Fetching weather data...")
	logger := log.New(os.Stderr, "WEATHER: ", log.LstdFlags)
	api := NewFreeWeatherAPI(coords.City, coords.Latitude, coords.Longitude, false, logger)
	defer api.Close()

	results := api.GetAllWeatherData()

	printHeader()
	displayRawData(results, coords.City)
	waitForEnter()
}

func viewMetrics() {
	printHeader()

	fmt.Println("VIEW METRICS")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println()

	city := getUserInput("Enter city name to view metrics: ")
	if city == "" {
		fmt.Println("City name cannot be empty.")
		waitForEnter()
		return
	}

	fmt.Printf("\nLooking up coordinates for %s...\n", city)

	ctx, cancel := context.WithTimeout(context.Background(), defaultGeocodeTimeout)
	defer cancel()

	coords, err := getCoordinatesFromCity(ctx, city)
	if err != nil {
		fmt.Printf("Error: Could not find coordinates for '%s'\n", city)
		fmt.Println("Please check the city name and try again.")
		waitForEnter()
		return
	}

	fmt.Printf("Found: %s (%.4f, %.4f)\n", coords.City, coords.Latitude, coords.Longitude)
	fmt.Println()

	fmt.Println("Fetching weather data to generate metrics...")
	logger := log.New(os.Stderr, "WEATHER: ", log.LstdFlags)
	api := NewFreeWeatherAPI(coords.City, coords.Latitude, coords.Longitude, true, logger)
	defer api.Close()

	_ = api.GetAllWeatherData()

	printHeader()
	displayMetrics(api)
	waitForEnter()
}

func mainMenu() {
	for {
		printHeader()

		fmt.Println("MAIN MENU")
		fmt.Println(strings.Repeat("=", 50))
		fmt.Println()

		fmt.Println("1. Fetch weather by city name (auto-detect coordinates)")
		fmt.Println("2. Fetch weather with custom coordinates")
		fmt.Println("3. View raw API data")
		fmt.Println("4. View metrics dashboard")
		fmt.Println("5. Clear cache")
		fmt.Println("6. Exit")
		fmt.Println()

		choice := getUserInput("Enter your choice (1-6): ")

		switch choice {
		case "1":
			fetchWeatherInteractive()
		case "2":
			fetchWeatherWithCoordinates()
		case "3":
			viewRawData()
		case "4":
			viewMetrics()
		case "5":
			clearCache()
		case "6":
			fmt.Println("\nThank you for using Weather Dashboard!")
			fmt.Println("Goodbye!")
			return
		default:
			fmt.Println("Invalid choice. Please try again.")
			time.Sleep(1 * time.Second)
		}
	}
}

func main() {
	if len(os.Args) > 1 {
		os.Exit(runCLI())
	}
	logger := log.New(os.Stderr, "WEATHER: ", log.LstdFlags)
	logger.Println("Starting Weather Dashboard application")
	mainMenu()
}

// A single reader preserves buffered input between menu prompts.
var inputReader = bufio.NewReader(os.Stdin)

const maximumResponseBytes = 2 * 1024 * 1024

func readLimited(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maximumResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maximumResponseBytes {
		return nil, fmt.Errorf("response exceeds size limit")
	}
	return data, nil
}

func readLimitedFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readLimited(file)
}

func terminalColor() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func paint(color, text string) string {
	if !terminalColor() {
		return text
	}
	return "\033[" + color + "m" + text + "\033[0m"
}

// Remove only cache entries matching the application's hash naming convention.
func clearOwnedCache(dir string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || len(name) != 37 || !strings.HasSuffix(name, ".json") {
			continue
		}
		if strings.Trim(name[:32], "0123456789abcdef") != "" {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func runCLI() int {
	city := flag.String("city", "", "City name or coordinate label")
	lat := flag.Float64("lat", math.NaN(), "Latitude")
	lon := flag.Float64("lon", math.NaN(), "Longitude")
	format := flag.String("format", "text", "text or json")
	noCache := flag.Bool("no-cache", false, "Disable persistent cache")
	metrics := flag.Bool("metrics", false, "Include collection metrics")
	watch := flag.Bool("watch", false, "Repeat collection")
	interval := flag.Duration("interval", 15*time.Minute, "Watch interval")
	flag.Parse()
	if *city == "" || (*format != "text" && *format != "json") || *interval < time.Minute {
		fmt.Fprintln(os.Stderr, "Specify --city, a valid format and interval >= 1m")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	coords := &Coordinates{City: *city, Latitude: *lat, Longitude: *lon}
	if math.IsNaN(*lat) && math.IsNaN(*lon) {
		var err error
		coords, err = getCoordinatesFromCity(ctx, *city)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if math.IsNaN(coords.Latitude) || math.IsNaN(coords.Longitude) || math.Abs(coords.Latitude) > 90 || math.Abs(coords.Longitude) > 180 {
		fmt.Fprintln(os.Stderr, "Invalid coordinates")
		return 2
	}
	api := NewFreeWeatherAPI(coords.City, coords.Latitude, coords.Longitude, !*noCache, log.New(os.Stderr, "weather: ", 0))
	defer api.Close()
	for {
		results := api.collect(ctx)
		if *format == "json" {
			report := struct {
				City      string                  `json:"city"`
				Retrieved time.Time               `json:"retrieved_at"`
				Providers map[string]*WeatherData `json:"providers"`
				Metrics   *MetricsSummary         `json:"metrics,omitempty"`
			}{City: coords.City, Retrieved: time.Now(), Providers: results}
			if *metrics {
				m := api.GetMetrics()
				report.Metrics = &m
			}
			if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
				return 1
			}
		} else {
			printHeader()
			displayWeatherData(results, coords.City)
			if *metrics {
				displayMetrics(api)
			}
		}
		if !*watch {
			if len(results) == 0 {
				return 1
			}
			return 0
		}
		if sleepWithContext(ctx, *interval) != nil {
			return 0
		}
	}
}

// Validate presence independently from numeric values: zero is a valid observation.
func requireCurrentFields(data []byte, fields ...string) error {
	var envelope struct {
		Current map[string]json.RawMessage `json:"current"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	for _, field := range fields {
		raw, ok := envelope.Current[field]
		if !ok || string(raw) == "null" {
			return fmt.Errorf("missing current observation: %s", field)
		}
	}
	return nil
}
