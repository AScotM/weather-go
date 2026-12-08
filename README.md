# weather-go 2.0 — Atmospheric Observatory

A Linux terminal client for Open-Meteo, WeatherAPI and wttr.in. Standard library only. Target: Go 1.27; local verification: Go 1.23.2.

## Build

```sh
go build -trimpath -o weather-go main.go
./weather-go
./weather-go --city Vilnius --metrics
./weather-go --city Vilnius --lat 54.6872 --lon 25.2797 --format json
./weather-go --city Vilnius --watch --interval 15m
```

WeatherAPI is optional: configure WEATHERAPI_KEY in the environment. City lookup uses Nominatim. Requests transmit the requested location to external providers. JSON watch output is newline-delimited. NO_COLOR disables colors. Cache is stored in .weather_cache relative to the working directory; use --no-cache to disable it. Existing cache files may retain their original permissions.

## Tests

```sh
go test main.go main_test.go
go vet main.go
```

## Scope

Current conditions only. Forecasts, provider observation timestamps, stale-cache fallback, Retry-After handling and comprehensive rate limiting are future work. Live provider integration has not been verified. The interactive menu is retained. The provider average is descriptive, not an accuracy guarantee.

GPL-3.0-or-later; see LICENSE.
