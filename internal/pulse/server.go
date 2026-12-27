package pulse

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/XiuGuang-Alter/pulse-go-monitor/web"
)

type App struct {
	store     *Store
	scheduler *Scheduler
	startedAt time.Time
}

func NewApp(store *Store, scheduler *Scheduler) *App {
	return &App{store: store, scheduler: scheduler, startedAt: time.Now()}
}
func jsonResponse(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}
func apiError(w http.ResponseWriter, err error) {
	var status int
	switch {
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrValidation), errors.Is(err, ErrLimit):
		status = http.StatusBadRequest
	case errors.Is(err, ErrBusy):
		status = http.StatusConflict
	case errors.Is(err, ErrStopped):
		status = http.StatusServiceUnavailable
	default:
		log.Printf("API内部错误（%T）", err)
		status = http.StatusInternalServerError
		err = errors.New("服务暂时无法完成请求，请查看服务日志")
	}
	jsonResponse(w, status, map[string]string{"error": err.Error()})
}
func decodeInput(w http.ResponseWriter, r *http.Request) (TargetInput, error) {
	var in TargetInput
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return in, errors.Join(ErrValidation, errors.New("JSON正文无效、字段未知或内容过大"))
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return in, errors.Join(ErrValidation, errors.New("正文只能包含一个JSON对象"))
	}
	return in, nil
}
func withID(next func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			apiError(w, ErrValidation)
			return
		}
		next(w, r, id)
	}
}

func (a *App) saveTarget(w http.ResponseWriter, r *http.Request, id int64) {
	in, err := decodeInput(w, r)
	if err != nil {
		apiError(w, err)
		return
	}
	target, err := a.store.SaveTarget(r.Context(), id, in)
	if err != nil {
		apiError(w, err)
		return
	}
	status := http.StatusOK
	if id == 0 {
		status = http.StatusCreated
	}
	jsonResponse(w, status, targetForDisplay(target))
	a.scheduler.Notify()
}

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", a.alertEvents)
	mux.HandleFunc("GET /api/incidents", a.incidentHistory)
	mux.HandleFunc("GET /api/incidents/{id}/checks", withID(a.incidentChecks))
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), storeOperationTimeout)
		defer cancel()
		if err := a.store.db.PingContext(ctx); err != nil {
			apiError(w, err)
			return
		}
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		jsonResponse(w, 200, map[string]any{
			"monitor_health":   a.scheduler.Health(time.Now()),
			"status":           "ok",
			"started_at":       a.startedAt.UnixMilli(),
			"server_time":      time.Now().UnixMilli(),
			"running":          a.scheduler.RunningCount(),
			"concurrency":      a.scheduler.concurrency,
			"heap_alloc_bytes": memory.HeapAlloc,
			"goroutines":       runtime.NumGoroutine(),
		})
	})
	mux.HandleFunc("GET /api/targets", func(w http.ResponseWriter, r *http.Request) {
		targets, err := a.store.ListTargets(r.Context())
		if err != nil {
			apiError(w, err)
			return
		}
		running := a.scheduler.RunningTimes()
		now := time.Now()
		display := make([]displayTarget, 0, len(targets))
		for _, target := range targets {
			run := running[target.ID]
			target.RunningSince = run.StartedAt
			target.RunningDeadline = run.Deadline
			target.Running = run.StartedAt > 0
			freshness := targetFreshness(target, now)
			target.Freshness = &freshness
			display = append(display, targetForDisplay(target))
		}
		jsonResponse(w, 200, display)
	})
	mux.HandleFunc("POST /api/targets", func(w http.ResponseWriter, r *http.Request) {
		a.saveTarget(w, r, 0)
	})
	mux.HandleFunc("PUT /api/targets/{id}", withID(a.saveTarget))
	mux.HandleFunc("DELETE /api/targets/{id}", withID(func(w http.ResponseWriter, r *http.Request, id int64) {
		if err := a.store.DeleteTarget(r.Context(), id); err != nil {
			apiError(w, err)
			return
		}
		w.WriteHeader(204)
		a.scheduler.Notify()
	}))
	mux.HandleFunc("POST /api/targets/{id}/check", withID(func(w http.ResponseWriter, r *http.Request, id int64) {
		if err := a.scheduler.Trigger(id); err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 202, map[string]string{"message": "检查已开始"})
	}))
	mux.HandleFunc("GET /api/targets/{id}/checks", withID(func(w http.ResponseWriter, r *http.Request, id int64) {
		query := r.URL.Query()
		var err error
		limit := 50
		var before int64
		if value := query.Get("limit"); value != "" {
			limit, err = strconv.Atoi(value)
			if err != nil {
				apiError(w, ErrValidation)
				return
			}
		}
		if value := query.Get("before_id"); value != "" {
			before, err = strconv.ParseInt(value, 10, 64)
			if err != nil {
				apiError(w, ErrValidation)
				return
			}
		}
		records, err := a.store.History(r.Context(), id, limit, before)
		if err != nil {
			apiError(w, err)
			return
		}
		for i := range records {
			records[i] = safeCheck(records[i])
		}
		var next int64
		if len(records) == limit {
			next = records[len(records)-1].ID
		}
		categories, err := a.store.ErrorCategories(r.Context(), id)
		if err != nil {
			apiError(w, err)
			return
		}
		retention, err := a.store.Retention(r.Context(), id)
		if err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 200, map[string]any{
			"retention":        retention,
			"items":            records,
			"next_before_id":   next,
			"error_categories": categories,
			"category_scope":   "retained_checks",
		})
	}))
	mux.HandleFunc("GET /api/targets/{id}/daily", withID(func(w http.ResponseWriter, r *http.Request, id int64) {
		var err error
		days := 30
		if raw := r.URL.Query().Get("days"); raw != "" {
			days, err = strconv.Atoi(raw)
			if err != nil {
				apiError(w, ErrValidation)
				return
			}
		}
		data, err := a.store.Daily(r.Context(), id, days)
		if err != nil {
			apiError(w, err)
			return
		}
		jsonResponse(w, 200, data)
	}))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, 404, map[string]string{"error": "接口不存在"})
	})
	mux.Handle("/", http.FileServer(http.FS(web.Assets)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(
			"Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'",
		)
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			jsonResponse(w, 403, map[string]string{"error": "仅允许本机访问"})
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.Host != r.Host || u.Scheme != "http" {
					jsonResponse(w, 403, map[string]string{"error": "不允许跨站修改"})
					return
				}
			}
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/check") {
				mux.ServeHTTP(w, r)
				return
			}
			if r.Method == "POST" || r.Method == "PUT" {
				media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if media != "application/json" {
					jsonResponse(w, 415, map[string]string{"error": "请使用 application/json"})
					return
				}
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}
