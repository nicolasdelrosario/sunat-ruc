package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/semaphore"
)

func validGatewayFixture(ruc string, captured time.Time) []byte {
	rows := []any{}
	report := map[string]string{"tiene_deuda": "NO", "mensaje": "¿Tiene deuda en cobranza coactiva mayor a una (1) UIT? | NO"}
	facturas := map[string]any{"facturas_autorizadas": rows, "facturas_baja": rows}
	history := map[string]any{
		"baja_razon_social": rows, "domicilio_fiscal": rows,
		"condicion_contribuyente": []any{map[string]string{"condicion": "-", "fecha_desde": "-", "fecha_hasta": "01/01/2000"}},
	}
	extra := map[string]any{
		"getinfHis": history, "getCantTrab": rows, "getLocAnex": rows, "getActPro": rows, "getActCPF": facturas,
		"getRepLeg":       []any{map[string]string{"nro_doc": "DOCUMENTO-FICTICIO", "tipo_doc": "PRUEBA", "nombre": "Representante de prueba", "cargo": "Gerente", "fecha_desde": "01/01/2000"}},
		"getReactivaPeru": report, "getPGarantiaCOVID19": report,
		"getInfoDC": "No se ha remitido deuda en cobranza coactiva que corresponda al contribuyente consultado.",
		"getInfoOT": "No se ha remitido períodos omisos en los últimos 5 años a la presentación que correspondan al contribuyente consultado.",
	}
	data := map[string]any{
		"ruc": ruc, "razon_social": "Empresa sintética", "tipo_contribuyente": "Sociedad", "estado": "ACTIVO", "condicion": "HABIDO",
		"direccion_fiscal": "Dirección de prueba", "fecha_inscripcion": "01/01/2000", "comprobantes_electronicos": []string{"FACTURA", "BOLETA"},
		"actividades_economicas": []string{"Actividad de prueba"}, "extra_info": extra, "establecimientos_anexos": rows,
		"representantes_legales": []any{map[string]string{"documento": "DOCUMENTO-FICTICIO", "tipo_documento": "PRUEBA", "nombre": "Representante de prueba", "cargo": "Gerente", "fecha_desde": "01/01/2000"}},
		"deuda_coactiva":         map[string]string{"tiene_deuda": "NO", "mensaje": extra["getInfoDC"].(string)},
	}
	result, err := json.Marshal(map[string]any{"ok": true, "ruc": ruc, "nivel": "completo", "consultado_en": captured, "desde_cache": true,
		"secciones": []string{"historico", "trabajadores", "reactiva", "anexos", "deuda_coactiva", "actas", "covid19", "otros_tributos", "facturas_fisicas", "representantes"}, "data": data})
	if err != nil {
		panic(err)
	}
	return result
}

const gatewayTestRUC = "00000000001"

func TestGatewayComplete(t *testing.T) {
	now := time.Now().UTC()
	captured := now.Add(-2 * time.Hour)
	result := parseGateway(t.Context(), validGatewayFixture(gatewayTestRUC, captured), gatewayTestRUC, now)
	entry := cacheEntry{Sections: result.sections}
	if !entry.captureTime(gatewayTestRUC, now).Equal(captured) || result.gatewayCached == nil || !*result.gatewayCached {
		t.Fatalf("invalid capture: status=%s sections=%d", result.failure, len(result.sections))
	}
	for _, key := range []string{"actas_probatorias", "facturas_fisicas", "trabajadores", "locales_anexos"} {
		if s := entry.Sections[key]; s.Status != "sin_datos" || !s.FetchedAt.Equal(captured) {
			t.Fatalf("%s: %#v", key, s)
		}
	}
	if entry.Sections["representantes_legales"].Data.([]table)[0].Rows[0][1] != "DOCUMENTO-FICTICIO" {
		t.Fatal("representante perdido")
	}
	ficha := entry.Sections["ficha"].Data.(map[string]any)
	if ficha["comprobantes_electronicos"] != "FACTURA, BOLETA" || ficha["fecha_de_inscripcion"] != "01/01/2000" {
		t.Fatal("campos de ficha perdidos")
	}
}

func TestGatewayRejectsIncompleteCaptures(t *testing.T) {
	now := time.Now().UTC()
	for name, change := range map[string]func(map[string]any, map[string]any, map[string]any){
		"error":              func(env, data, extra map[string]any) { env["ok"] = false },
		"nivel":              func(env, data, extra map[string]any) { env["nivel"] = "basico" },
		"ruc":                func(env, data, extra map[string]any) { env["ruc"] = "00000000000" },
		"ruc_ficha":          func(env, data, extra map[string]any) { data["ruc"] = "00000000000" },
		"ficha":              func(env, data, extra map[string]any) { delete(data, "tipo_contribuyente") },
		"consulta_sin_fecha": func(env, data, extra map[string]any) { delete(env, "consultado_en") },
		"futura":             func(env, data, extra map[string]any) { env["consultado_en"] = now.Add(time.Second) },
		"caducada":           func(env, data, extra map[string]any) { env["consultado_en"] = now.Add(-staleTTL) },
		"lista_parcial":      func(env, data, extra map[string]any) { env["secciones"] = env["secciones"].([]any)[1:] },
		"actas_ausentes":     func(env, data, extra map[string]any) { delete(extra, "getActPro") },
		"actas_nulas":        func(env, data, extra map[string]any) { extra["getActPro"] = nil },
		"historico_parcial": func(env, data, extra map[string]any) {
			delete(extra["getinfHis"].(map[string]any), "baja_razon_social")
		},
		"facturas_parcial":     func(env, data, extra map[string]any) { extra["getActCPF"] = map[string]any{} },
		"detalle_desconocido":  func(env, data, extra map[string]any) { extra["getInfoOT"] = "Intente luego" },
		"datos_parciales":      func(env, data, extra map[string]any) { extra["getCantTrab"] = []any{map[string]any{"periodo": "2025"}} },
		"copias_distintas":     func(env, data, extra map[string]any) { data["representantes_legales"] = []any{} },
		"deuda_contradictoria": func(env, data, extra map[string]any) { data["deuda_coactiva"].(map[string]any)["tiene_deuda"] = "SI" },
		"programa_contradictorio": func(env, data, extra map[string]any) {
			extra["getReactivaPeru"].(map[string]any)["tiene_deuda"] = "SI"
		},
		"programa_sin_respuesta": func(env, data, extra map[string]any) {
			delete(extra["getReactivaPeru"].(map[string]any), "tiene_deuda")
		},
	} {
		t.Run(name, func(t *testing.T) {
			var env map[string]any
			if err := json.Unmarshal(validGatewayFixture(gatewayTestRUC, now), &env); err != nil {
				t.Fatal(err)
			}
			data := env["data"].(map[string]any)
			change(env, data, data["extra_info"].(map[string]any))
			raw, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			got := parseGateway(t.Context(), raw, gatewayTestRUC, now)
			if got.sections != nil || got.absent || got.failure == "" {
				t.Fatalf("resultado inválido aceptado en %s", name)
			}
		})
	}
}

func TestGatewayHTTP(t *testing.T) {
	captured := time.Now().UTC().Add(-time.Minute)
	body := validGatewayFixture(gatewayTestRUC, captured)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"ok", 200, string(body)},
		{"json_invalido", 200, string(body) + "{}"},
		{"redireccion", 302, ""},
		{"no_hallado", 404, ""},
		{"pausa", 429, ""},
		{"tamano", 200, strings.Repeat(" ", maxDetailSize+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			transport := retryTransport(func(r *http.Request) (*http.Response, error) {
				count++
				if r.URL.String() != "https://fixture.invalid/service/v1/ruc/"+gatewayTestRUC || r.Header.Get("apikey") != "fixture" || r.Header.Get("Authorization") != "" || r.Method != "GET" {
					t.Fatal("solicitud inesperada")
				}
				h := http.Header{}
				h.Set("Location", "https://other.invalid")
				h.Set("Retry-After", "120")
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			result := gatewayOnline("https://fixture.invalid/service/", "fixture", transport)(context.Background(), gatewayTestRUC)
			if count != 1 || (result.sections != nil) != (tc.name == "ok") || result.absent {
				t.Fatalf("estado/llamadas incorrectos: %s %d", result.failure, count)
			}
			if (tc.status == 429) != (!result.pauseUntil.IsZero()) {
				t.Fatal("pausa incorrecta")
			}
		})
	}
}

func TestGatewayConfiguration(t *testing.T) {
	for _, tc := range []struct {
		url, key string
		valid    bool
	}{
		{"", "", true}, {"https://fixture.invalid/service/", "fixture", true},
		{"", "fixture", false}, {"https://fixture.invalid", "", false}, {"http://fixture.invalid", "fixture", false},
		{"https://persona@fixture.invalid", "fixture", false}, {"https://fixture.invalid/path?q=1", "fixture", false},
		{"https://fixture.invalid/#", "fixture", false}, {"https://fixture.invalid", "bad\nvalue", false},
	} {
		if (validateGatewayConfig(tc.url, tc.key) == nil) != tc.valid {
			t.Errorf("resultado de configuración inesperado para %q", tc.url)
		}
	}
}

func TestGatewayClockSkewFirstRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		skew       time.Duration
		wantStatus int
	}{
		{"observado", 47 * time.Millisecond, http.StatusOK},
		{"limite", 250 * time.Millisecond, http.StatusOK},
		{"excede_limite", 250*time.Millisecond + time.Nanosecond, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, _ := samplePadron(t)
				cache := &memoryCache{}
				a := api{token: testToken, padron: p, cache: cache, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
				start := time.Now()
				captured := start.Add(tc.skew)
				calls := 0
				a.gateway = gatewayOnline("https://fixture.invalid", "fixture", retryTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					return gatewayHTTPResponse(r, http.StatusOK, validGatewayFixture(testRUC, captured)), nil
				}))
				response := perform(a.handler(), testRUC, testToken)
				if calls != 1 || response.Code != tc.wantStatus {
					t.Fatalf("llamadas al gateway=%d, HTTP=%d; esperado 1 y %d", calls, response.Code, tc.wantStatus)
				}
				if tc.wantStatus == http.StatusServiceUnavailable {
					assertUnavailable(t, response)
					if !time.Now().Equal(start) || cache.writes[testRUC] != 0 {
						t.Fatal("la API esperó o guardó una captura con un adelanto excesivo")
					}
					return
				}
				var body struct {
					Captured time.Time         `json:"consulta_sunat_en"`
					Sections map[string]detail `json:"detalle_sunat"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if !time.Now().Equal(captured) || !body.Captured.Equal(captured) || len(body.Sections) != 11 {
					t.Fatalf("espera=%s, fecha=%s, secciones=%d", time.Since(start), body.Captured, len(body.Sections))
				}
				for key, section := range body.Sections {
					if !section.FetchedAt.Equal(captured) {
						t.Fatalf("se cambió la fecha original de %s", key)
					}
				}
			})
		})
	}
}

func TestGatewayClockSkewHonorsContext(t *testing.T) {
	for _, mode := range []string{"cancelacion", "plazo"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const budget = 10 * time.Millisecond
				start := time.Now()
				var ctx context.Context
				var cancel context.CancelFunc
				if mode == "cancelacion" {
					ctx, cancel = context.WithCancel(t.Context())
					time.AfterFunc(budget, cancel)
				} else {
					ctx, cancel = context.WithTimeout(t.Context(), budget)
				}
				defer cancel()
				calls := 0
				fetch := gatewayOnline("https://fixture.invalid", "fixture", retryTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					return gatewayHTTPResponse(r, http.StatusOK, validGatewayFixture(testRUC, start.Add(47*time.Millisecond))), nil
				}))
				result := fetch(ctx, testRUC)
				elapsed := time.Since(start)
				if calls != 1 || result.failure == "" || result.sections != nil || elapsed > budget || (mode == "cancelacion" && elapsed != budget) {
					t.Fatalf("llamadas=%d, fallo=%q, secciones=%d, espera=%s", calls, result.failure, len(result.sections), elapsed)
				}
			})
		})
	}
}

func TestGatewayNormalizedSectionsAndNewCapture(t *testing.T) {
	now := time.Now().UTC()
	var env map[string]any
	if err := json.Unmarshal(validGatewayFixture(gatewayTestRUC, now), &env); err != nil {
		t.Fatal(err)
	}
	env["desde_cache"] = false
	data := env["data"].(map[string]any)
	extra := data["extra_info"].(map[string]any)
	history := extra["getinfHis"].(map[string]any)
	data["informacion_historica"] = map[string]any{
		"razon_social_anteriores": history["baja_razon_social"], "condicion_anteriores": history["condicion_contribuyente"], "direccion_anteriores": history["domicilio_fiscal"],
	}
	data["reactiva_peru"] = map[string]any{"mensaje": extra["getReactivaPeru"].(map[string]any)["mensaje"], "tiene_deuda_mayor_1_uit": "NO"}
	data["cantidad_trabajadores"] = []map[string]string{{"periodo": "2024-01", "trabajadores": "3", "pensionistas": "0", "prestadores": "1"}}
	data["facturas_fisicas"] = map[string]any{
		"facturas_autorizadas": []map[string]string{{"nro_autorizacion": "PRUEBA", "fecha_autorizacion": "01/01/2000", "comprobante": "Factura", "serie": "X", "del": "1", "al": "2"}},
		"facturas_baja":        []any{},
	}
	data["establecimientos_anexos"] = []map[string]string{{"codigo": "PRUEBA", "tipo": "Tienda", "direccion": "Dirección de prueba", "actividad": "", "departamento": "", "provincia": "", "distrito": ""}}
	extra["getActPro"] = []map[string]string{{"nro_acta": "ACTA-PRUEBA", "fecha": "01/01/2000", "lugar": "Prueba", "infraccion": "Prueba", "descripcion": "", "nro_ri_roz": "", "tipo_ri_roz": "", "acta_reconocimiento": ""}}
	for _, key := range []string{"getinfHis", "getRepLeg", "getCantTrab", "getActCPF", "getLocAnex", "getInfoDC", "getReactivaPeru"} {
		delete(extra, key)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	result := parseGateway(t.Context(), raw, gatewayTestRUC, now)
	if result.gatewayCached == nil || *result.gatewayCached || len(result.sections) != 11 {
		t.Fatalf("captura nueva inválida: %s", result.failure)
	}
	for _, key := range []string{"historico", "representantes_legales", "trabajadores", "facturas_fisicas", "actas_probatorias", "locales_anexos", "deuda_coactiva", "reactiva_peru"} {
		if result.sections[key].Status != "disponible" {
			t.Fatalf("datos de %s perdidos", key)
		}
	}
}

func TestGatewayRejectsUnconfirmedTaxReports(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct{ action, message, stage string }{
		{"getInfoDC", "Monto Periodo", "deuda_coactiva"},
		{"getInfoDC", "Error al consultar el monto del periodo", "deuda_coactiva"},
		{"getInfoOT", "Periodo Formulario Tributo", "otros_tributos"},
		{"getInfoOT", "No fue posible consultar el periodo del tributo 202601", "otros_tributos"},
	} {
		var env map[string]any
		if err := json.Unmarshal(validGatewayFixture(gatewayTestRUC, now), &env); err != nil {
			t.Fatal(err)
		}
		data := env["data"].(map[string]any)
		data["extra_info"].(map[string]any)[tc.action] = tc.message
		delete(data, "deuda_coactiva")
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		result := parseGateway(t.Context(), raw, gatewayTestRUC, now)
		if result.stage != tc.stage || result.sections != nil || result.absent {
			t.Errorf("respuesta ambigua aceptada o sin diagnóstico de sección en %s", tc.stage)
		}
	}
	for _, indicator := range []any{"SI", "DESCONOCIDO", "", nil} {
		raw, err := json.Marshal(map[string]any{
			"mensaje":     "No se ha remitido deuda en cobranza coactiva que corresponda al contribuyente consultado.",
			"tiene_deuda": indicator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := gatewayTables("getInfoDC", raw, true); ok {
			t.Errorf("indicador no confirmado: %v", indicator)
		}
	}
}
