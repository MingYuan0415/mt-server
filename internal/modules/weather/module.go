package weather

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/MingYuan0415/mt-server/internal/platform/auth"
	"github.com/MingYuan0415/mt-server/internal/platform/httpapi"
	"github.com/MingYuan0415/mt-server/internal/platform/location"
)

// Module exposes the weather service through the shared module lifecycle.
type Module struct {
	service *Service
	limiter *location.ChangeLimiter
	names   *location.DisplayNames
	source  *location.Source
	logger  *slog.Logger
}

// NewModule constructs the weather HTTP module with optional display localization.
func NewModule(service *Service, limiter *location.ChangeLimiter, names *location.DisplayNames,
	source *location.Source, logger *slog.Logger) *Module {
	return &Module{service: service, limiter: limiter, names: names, source: source, logger: logger}
}

// Name returns the health registry name.
func (m *Module) Name() string { return "weather" }

// RegisterRoutes installs versioned weather endpoints.
func (m *Module) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/weather/current", m.handle(KindCurrent))
	mux.HandleFunc("GET /api/v1/weather/hourly", m.handle(KindHourly))
	mux.HandleFunc("GET /api/v1/weather/daily", m.handle(KindDaily))
	mux.HandleFunc("GET /api/v1/weather/alerts", m.handle(KindAlerts))
}

// Start has no eager work because location is request-specific.
func (m *Module) Start(context.Context) error { return nil }

// Ready reports provider circuit state.
func (m *Module) Ready() error { return m.service.Ready() }

// Close stops background refreshes.
func (m *Module) Close(ctx context.Context) error { return m.service.Close(ctx) }

func (m *Module) handle(kind Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			httpapi.WriteError(w, r, http.StatusUnauthorized,
				"unauthorized", "authentication required")
			return
		}
		point, _, err := m.source.EffectivePoint(r)
		if err != nil {
			switch {
			case errors.Is(err, location.ErrPartial):
				httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_location",
					"device location headers must be provided all together or not at all")
			case errors.Is(err, location.ErrInvalid):
				httpapi.WriteError(w, r, http.StatusBadRequest,
					"invalid_location", "device location headers are invalid")
			case errors.Is(err, location.ErrRequired):
				httpapi.WriteError(w, r, http.StatusBadRequest,
					"location_required", "device location headers are required")
			default:
				httpapi.WriteError(w, r, http.StatusServiceUnavailable,
					"location_unavailable", "device location could not be determined")
			}
			return
		}
		if allowed, retry := m.limiter.Allow(principal.DeviceID, point.CacheKey()); !allowed {
			seconds := int64((retry + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			httpapi.WriteError(w, r, http.StatusTooManyRequests,
				"location_rate_limited", "device location changed too frequently")
			return
		}
		// Best-effort display localization runs concurrently with the weather
		// fetch so a slow upstream lookup never serializes behind the fetch.
		// The goroutine is always joined before the handler returns so a
		// runtime swap can never close the provider while the lookup is in
		// flight.
		type lookupResult struct {
			metadata   location.LocalizedMetadata
			panicValue any
		}
		var localized chan lookupResult
		var cancelLocalize context.CancelFunc
		// The hint can only skip a display lookup. The effective point always comes from the source.
		if m.names != nil && r.Header.Get("X-MT-Known-Location-Key") != point.Key {
			localizeCtx, cancel := context.WithTimeout(r.Context(), location.LocalizationTimeout)
			cancelLocalize = cancel
			localized = make(chan lookupResult, 1)
			go func() {
				var result lookupResult
				defer func() {
					result.panicValue = recover()
					localized <- result
				}()
				result.metadata = m.names.Lookup(localizeCtx, principal.DeviceID, point)
			}()
		}
		envelope, err := m.service.Get(r.Context(), kind, point)
		if cancelLocalize != nil {
			if err != nil {
				cancelLocalize()
			}
			result := <-localized
			cancelLocalize()
			if result.panicValue != nil {
				panic(result.panicValue)
			}
			point, _ = location.ApplyLocalized(point, result.metadata)
		}
		if err != nil {
			status := http.StatusServiceUnavailable
			code := "weather_unavailable"
			message := "weather data is temporarily unavailable"
			if errors.Is(err, context.DeadlineExceeded) {
				status = http.StatusGatewayTimeout
				code = "upstream_timeout"
				message = "weather provider timed out"
			}
			m.logger.Warn("weather request failed", "kind", kind,
				"request_id", httpapi.RequestID(r.Context()), "error", err)
			httpapi.WriteError(w, r, status, code, message)
			return
		}
		envelope.Location = PublicLocation{
			City: point.City, District: point.District, Region: point.Region,
			Country: point.Country, Timezone: point.Timezone, Source: point.Source,
			Provider: point.Provider, Precision: point.Precision, LocationKey: point.Key,
		}
		httpapi.WriteJSON(w, http.StatusOK, envelope)
	}
}
