package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

type api struct {
	token          string
	padron         *padron
	cache          detailCache
	online         func(context.Context, string) sunatResult
	gateway        func(context.Context, string) sunatResult
	ttl            time.Duration
	timeout        time.Duration
	limiter        *semaphore.Weighted
	group          singleflight.Group
	backoff        atomic.Pointer[time.Time]
	gatewayBackoff atomic.Pointer[time.Time]
}

type detail struct {
	Status    string    `json:"estado"`
	FetchedAt time.Time `json:"consultado_en"`
	Data      any       `json:"datos"`
}

type detailCache interface {
	read(context.Context, string) (cacheEntry, error)
	write(context.Context, string, cacheEntry) error
}

type cacheEntry struct {
	Sections    map[string]detail `json:"secciones,omitempty"`
	RetryAt     time.Time         `json:"reintentar_en"`
	AbsentUntil time.Time         `json:"ausente_hasta"`
}

func (a *api) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"estado": "en_ejecucion"})
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		snap, state := a.padron.status()
		status := http.StatusOK
		if snap == nil {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]any{"estado": state, "padron": snap, "consulta_en_linea": a.online != nil || a.gateway != nil})
	})
	mux.HandleFunc("GET /v1/ruc/{ruc}", a.lookup)
	return mux
}

func (a *api) lookup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	got, want := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(a.token))
	if !bearer || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "no_autorizado"})
		return
	}
	ruc := r.PathValue("ruc")
	if !validRUC(ruc) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ruc_invalido"})
		return
	}
	taxpayer, snap, err := a.padron.lookup(r.Context(), ruc)
	if err != nil {
		log.Print("No se pudo consultar el padrón local")
	}
	inPadron := taxpayer != nil
	groupKey := ruc
	if inPadron {
		groupKey += ":padron"
	}
	pending := a.group.DoChan(groupKey, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), a.timeout)
		defer cancel()
		return a.details(ctx, ruc, inPadron), nil
	})
	var entry cacheEntry
	select {
	case result := <-pending:
		entry = result.Val.(cacheEntry)
	case <-r.Context().Done():
		return
	}
	now := time.Now()
	if err == nil && taxpayer == nil && now.Before(entry.AbsentUntil) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "ruc_no_encontrado"})
		return
	}
	if err != nil || taxpayer == nil || snap == nil || now.Sub(entry.captureTime(ruc, now)) >= staleTTL {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "fuentes_indisponibles"})
		return
	}
	type detailResponse struct {
		Status    string    `json:"estado"`
		FetchedAt time.Time `json:"consultado_en"`
		Stale     bool      `json:"desactualizado,omitempty"`
		Data      any       `json:"datos,omitempty"`
	}
	sections := make(map[string]detailResponse, len(entry.Sections))
	var latest time.Time
	for name, data := range entry.Sections {
		sections[name] = detailResponse{data.Status, data.FetchedAt, now.Sub(data.FetchedAt) >= a.ttl, data.Data}
		if data.FetchedAt.After(latest) {
			latest = data.FetchedAt
		}
	}
	response := map[string]any{
		"ruc": ruc, "contribuyente": taxpayer, "padron": snap,
		"consulta_sunat_en": latest, "detalle_sunat": sections,
	}
	writeJSON(w, http.StatusOK, response)
}

// A capture expires with its oldest section.
func (entry cacheEntry) captureTime(ruc string, now time.Time) time.Time {
	ficha := entry.Sections["ficha"]
	data, _ := ficha.Data.(map[string]any)
	if len(entry.Sections) != len(sunatSections) || ficha.Status != "disponible" || !validFicha(data, ruc) {
		return time.Time{}
	}
	oldest := ficha.FetchedAt
	for _, section := range sunatSections {
		item := entry.Sections[section.key]
		if item.FetchedAt.IsZero() || item.FetchedAt.After(now) {
			return time.Time{}
		}
		if section.key != "ficha" && !item.confirmedSection() {
			return time.Time{}
		}
		if item.FetchedAt.Before(oldest) {
			oldest = item.FetchedAt
		}
	}
	return oldest
}

func (d detail) confirmedSection() bool {
	tables, ok := d.Data.([]table)
	if d.Status == "sin_datos" {
		return d.Data == nil || (ok && len(tables) == 0)
	}
	if d.Status != "disponible" || len(tables) == 0 {
		return false
	}
	for _, table := range tables {
		if len(table.Columns) == 0 || len(table.Rows) == 0 {
			return false
		}
		for _, row := range table.Rows {
			if len(row) != len(table.Columns) {
				return false
			}
		}
	}
	return true
}

func (a *api) details(ctx context.Context, ruc string, inPadron bool) cacheEntry {
	if a.cache == nil {
		return cacheEntry{}
	}
	entry, err := a.cache.read(ctx, ruc)
	if err != nil {
		return cacheEntry{}
	}
	now := time.Now()
	oldest := entry.captureTime(ruc, now)
	fresh := now.Sub(oldest) < a.ttl
	if fresh && inPadron {
		return entry
	}
	if now.Sub(oldest) >= staleTTL {
		entry = cacheEntry{}
	}
	direct := captureSource{"sunat", ruc + ":reintento", a.online, &a.backoff}
	retry, err := a.cache.read(ctx, direct.retryKey)
	if err != nil {
		return entry
	}
	if !inPadron && now.Before(retry.AbsentUntil) {
		return cacheEntry{AbsentUntil: retry.AbsentUntil}
	}
	if fresh {
		return entry
	}
	var sources []captureSource
	if direct.ready(retry, now) {
		sources = append(sources, direct)
	}
	if a.gateway != nil {
		gateway := captureSource{"gateway", ruc + ":gateway:reintento", a.gateway, &a.gatewayBackoff}
		if retry, err := a.cache.read(ctx, gateway.retryKey); err == nil && gateway.ready(retry, now) {
			sources = append(sources, gateway)
		}
	}
	if len(sources) == 0 || !a.limiter.TryAcquire(1) {
		return entry
	}
	defer a.limiter.Release(1)
	for i, source := range sources {
		if ctx.Err() != nil {
			break
		}
		if pause := source.backoff.Load(); pause != nil && time.Now().Before(*pause) {
			continue
		}
		result := source.fetch(ctx, ruc, i+1 < len(sources))
		now = time.Now()
		source.recordPause(result, now)
		retry = cacheEntry{RetryAt: now.Add(min(5*time.Minute, a.ttl))}
		if source.name == "sunat" && result.absent && result.failure == "" {
			retry.AbsentUntil = retry.RetryAt
			a.save(ctx, source.retryKey, retry)
			if !inPadron {
				return retry
			}
			continue
		}
		capture := cacheEntry{Sections: result.sections}
		at := capture.captureTime(ruc, now)
		if result.failure == "" && !result.absent && !at.IsZero() && now.Sub(at) < staleTTL {
			if at.After(oldest) {
				entry, oldest = capture, at
				a.save(ctx, ruc, entry)
			}
			if now.Sub(oldest) < a.ttl {
				return entry
			}
		} else {
			if result.failure == "" {
				result.stage, result.failure = "validacion", "captura_invalida"
			}
			log.Printf("Consulta incompleta fuente=%s etapa=%s causa=%s http=%d", source.name, result.stage, result.failure, result.httpStatus)
		}
		a.save(ctx, source.retryKey, retry)
	}
	if time.Since(oldest) >= staleTTL {
		return cacheEntry{}
	}
	return entry
}

type captureSource struct {
	name, retryKey string
	query          func(context.Context, string) sunatResult
	backoff        *atomic.Pointer[time.Time]
}

func (s captureSource) ready(retry cacheEntry, now time.Time) bool {
	pause := s.backoff.Load()
	return s.query != nil && !now.Before(retry.RetryAt) && (pause == nil || !now.Before(*pause))
}

func (s captureSource) fetch(ctx context.Context, ruc string, hasFallback bool) sunatResult {
	if deadline, ok := ctx.Deadline(); ok && hasFallback {
		directCtx, cancel := context.WithTimeout(ctx, min(6*time.Second, time.Until(deadline)/3))
		defer cancel()
		return s.query(directCtx, ruc)
	}
	return s.query(ctx, ruc)
}

func (s captureSource) recordPause(result sunatResult, now time.Time) {
	pause := result.pauseUntil
	if pause.IsZero() && len(result.sections) == 0 && !result.absent {
		pause = now.Add(sunatDefaultPause)
	}
	if !pause.IsZero() {
		for prev := s.backoff.Load(); prev == nil || pause.After(*prev); prev = s.backoff.Load() {
			if s.backoff.CompareAndSwap(prev, &pause) {
				return
			}
		}
	}
}

func (a *api) save(ctx context.Context, key string, entry cacheEntry) {
	if err := a.cache.write(ctx, key, entry); err != nil {
		log.Print("No se pudo guardar la consulta en Redis")
	}
}

func validRUC(value string) bool {
	if len(value) != 11 {
		return false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
