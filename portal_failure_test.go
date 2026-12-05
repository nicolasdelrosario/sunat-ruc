package main

import (
	"context"
	"net/http"
	"syscall"
	"testing"
)

func TestPortalFailureIdentifiesFirstFailedStep(t *testing.T) {
	const lookupSDK = `<script src="/sunatrecaptcha/3.0.2/sunatrecaptcha3.js"></script>`
	const lookupCaptcha = `function getTokenCaptcha3() {
		grecaptcha.execute(site_key_sunat, {action: 'consultaRUC01'}).then(function(token) { enviaAceptar(token); });
	}`
	for _, tc := range []struct {
		name, stage, reason string
		step, status        int
		body                string
		err                 error
	}{
		{"timeout", "entrada", "timeout", 1, 0, "", context.DeadlineExceeded},
		{"conexión", "entrada", "transporte", 1, 0, "", syscall.ECONNRESET},
		{"formulario ausente", "formulario", "formulario_invalido", 1, 200, "<p>Inicio</p>", nil},
		{"SDK sin uso en la consulta", "formulario", "formulario_invalido", 1, 200, lookupSDK + `<script>grecaptcha.execute(key, {action: 'analytics'});</script>`, nil},
		{"verificación sin activar", "formulario", "formulario_invalido", 1, 200, lookupSDK + "<script>" + lookupCaptcha + "</script>", nil},
		{"verificación requerida para buscar RUC", "entrada", "verificacion", 1, 200, retryForm + lookupSDK + "<script>" + lookupCaptcha +
			`btnAceptar.bind('click', function() { getTokenCaptcha3(); });</script>`, nil},
		{"método desconocido", "formulario", "formulario_invalido", 1, 200, "<form method='patch'><input name='nroRuc'></form>", nil},
		{"error de aplicación", "ficha", "pagina_error", 2, 200, "<p>Surgieron problemas al procesar la consulta.</p>", nil},
		{"bloqueo HTTP", "ficha", "http", 2, 403, "", nil},
		{"ausencia confirmada", "", "", 2, 200, "<p>El número de RUC consultado no existe.</p>", nil},
		{"límite", "historico", "limite", 3, 429, "", nil},
		{"desafío", "historico", "verificacion", 3, 200, "<p>Verify you are human</p>", nil},
		{"error de sección", "historico", "pagina_error", 3, 200, "<title>Página de error</title>", nil},
		{"detalle incompleto", "historico", "contenido_invalido", 3, 200, "<p>Texto genérico</p>", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := retryTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				switch {
				case calls > tc.step:
					t.Fatal("el portal recibió una consulta después del primer fallo")
				case calls == tc.step:
					if tc.err != nil {
						return nil, tc.err
					}
					return retryResponse(req, tc.status, tc.body), nil
				case calls == 1:
					return retryResponse(req, 200, retryForm), nil
				}
				return retryResponse(req, 200, retryFicha), nil
			})
			res := sunatOnline("https://example.test/inicio", transport, 0)(t.Context(), testRUC)
			status := tc.status
			if res.absent {
				status = 0
			}
			if calls != tc.step || res.stage != tc.stage || res.failure != tc.reason || res.httpStatus != status || res.absent != (tc.reason == "") {
				t.Errorf("llamadas=%d etapa=%q motivo=%q estado=%d ausente=%t", calls, res.stage, res.failure, res.httpStatus, res.absent)
			}
			if tc.step == 3 && res.sections["ficha"].Status != "disponible" {
				t.Error("se perdió la ficha obtenida antes del fallo")
			}
		})
	}
}
