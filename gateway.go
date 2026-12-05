package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

const gatewayMaxClockSkew = 250 * time.Millisecond

func validateGatewayConfig(baseURL, apiKey string) error {
	if baseURL == "" && apiKey == "" {
		return nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(baseURL, "#") {
		return errors.New("SUNAT_GATEWAY_URL debe ser una URL base HTTPS sin usuario, consulta ni fragmento")
	}
	if strings.TrimSpace(apiKey) == "" || strings.TrimSpace(apiKey) != apiKey || !httpguts.ValidHeaderFieldValue(apiKey) {
		return errors.New("se requiere una clave válida para el gateway SUNAT")
	}
	return nil
}

func gatewayOnline(baseURL, apiKey string, transport http.RoundTripper) func(context.Context, string) sunatResult {
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return func(ctx context.Context, ruc string) sunatResult {
		failed := sunatResult{stage: "gateway", failure: "configuracion"}
		if baseURL == "" || !validRUC(ruc) || validateGatewayConfig(baseURL, apiKey) != nil {
			return failed
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/ruc/"+ruc, nil)
		if err != nil {
			return failed
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("apikey", apiKey)
		resp, err := client.Do(req)
		if err != nil {
			failed.failure = "transporte"
			return failed
		}
		defer resp.Body.Close()
		failed.httpStatus = resp.StatusCode
		if resp.StatusCode != http.StatusOK {
			failed.failure = "http"
			if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "") {
				failed.pauseUntil = retryAfterTime(resp.Header.Get("Retry-After"), time.Now())
			}
			return failed
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxDetailSize+1))
		if err != nil || len(body) > maxDetailSize {
			failed.failure = "cuerpo_invalido"
			return failed
		}
		return parseGateway(ctx, body, ruc, time.Now())
	}
}

// The provider declares coverage using public section names. Its original
// and normalized representations must agree whenever it supplies both.
var gatewaySections = map[string]struct{ declared, normalized string }{
	"getinfHis":           {"historico", "informacion_historica"},
	"getCantTrab":         {"trabajadores", "cantidad_trabajadores"},
	"getReactivaPeru":     {"reactiva", "reactiva_peru"},
	"getLocAnex":          {"anexos", "establecimientos_anexos"},
	"getInfoDC":           {"deuda_coactiva", "deuda_coactiva"},
	"getActPro":           {"actas", ""},
	"getPGarantiaCOVID19": {"covid19", "programa_covid19"},
	"getInfoOT":           {"otros_tributos", "info_otros_tributos"},
	"getActCPF":           {"facturas_fisicas", "facturas_fisicas"},
	"getRepLeg":           {"representantes", "representantes_legales"},
}

func parseGateway(ctx context.Context, body []byte, ruc string, receivedAt time.Time) sunatResult {
	var response struct {
		OK       bool                       `json:"ok"`
		RUC      string                     `json:"ruc"`
		Level    string                     `json:"nivel"`
		Sections []string                   `json:"secciones"`
		Captured time.Time                  `json:"consultado_en"`
		Cached   *bool                      `json:"desde_cache"`
		Data     map[string]json.RawMessage `json:"data"`
	}
	failed := sunatResult{stage: "gateway", failure: "respuesta_invalida", httpStatus: http.StatusOK}
	if json.Unmarshal(body, &response) != nil || !response.OK || response.Level != "completo" || response.RUC != ruc ||
		response.Captured.IsZero() || response.Captured.Sub(receivedAt) > gatewayMaxClockSkew || receivedAt.Sub(response.Captured) >= staleTTL {
		return failed
	}
	failed.stage = "ficha"
	ficha := gatewayFicha(response.Data)
	if !validFicha(ficha, ruc) {
		return failed
	}
	failed.stage = "extra_info"
	var extra map[string]json.RawMessage
	if raw, exists := response.Data["extra_info"]; exists && (json.Unmarshal(raw, &extra) != nil || extra == nil) {
		return failed
	}
	sections := map[string]detail{"ficha": {Status: "disponible", FetchedAt: response.Captured, Data: ficha}}
	for _, section := range sunatSections[1:] {
		failed.stage = section.key
		keys := gatewaySections[section.action]
		if !slices.Contains(response.Sections, keys.declared) {
			return failed
		}
		raw, hasOriginal := extra[section.action]
		normalized, hasCopy := response.Data[keys.normalized]
		hasCopy = hasCopy && keys.normalized != ""
		if !hasOriginal && !hasCopy {
			return failed
		}
		var tables []table
		if hasOriginal {
			var ok bool
			tables, ok = gatewayTables(section.action, raw, false)
			if !ok {
				return failed
			}
		}
		if hasCopy {
			copyTables, ok := gatewayTables(section.action, normalized, true)
			if !ok || (hasOriginal && !reflect.DeepEqual(tables, copyTables)) {
				return failed
			}
			tables = copyTables
		}
		status := "disponible"
		if len(tables) == 0 {
			status = "sin_datos"
		}
		sections[section.key] = detail{Status: status, Data: tables, FetchedAt: response.Captured}
	}
	failed.stage = "captura"
	// Keep the provider's timestamp and wait only if validation finished before it.
	if wait := time.Until(response.Captured); wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(min(wait, gatewayMaxClockSkew)):
		}
	}
	if ctx.Err() != nil {
		failed.failure = "consulta_interrumpida"
		return failed
	}
	now := time.Now()
	if now.Sub((cacheEntry{Sections: sections}).captureTime(ruc, now)) >= staleTTL {
		return failed
	}
	return sunatResult{sections: sections, gatewayCached: response.Cached}
}

func gatewayFicha(data map[string]json.RawMessage) map[string]any {
	ficha := make(map[string]any)
	for source, target := range map[string]string{
		"ruc": "ruc", "razon_social": "razon_social", "tipo_contribuyente": "tipo_contribuyente",
		"estado": "estado_del_contribuyente", "condicion": "condicion_del_contribuyente", "direccion_fiscal": "domicilio_fiscal",
		"nombre_comercial": "nombre_comercial", "fecha_inscripcion": "fecha_de_inscripcion", "fecha_inicio_actividades": "fecha_de_inicio_de_actividades",
		"sistema_emision_comprobante": "sistema_emision_de_comprobante", "actividad_comercio_exterior": "actividad_comercio_exterior",
		"sistema_contabilidad": "sistema_contabilidad", "emisor_electronico_desde": "emisor_electronico_desde", "afiliado_ple_desde": "afiliado_al_ple_desde",
	} {
		if raw, ok := data[source]; ok {
			var value string
			if json.Unmarshal(raw, &value) != nil {
				return nil
			}
			if value != "" && (value != "-" || target == "domicilio_fiscal") {
				ficha[target] = value
			}
		}
	}
	for source, target := range map[string]string{
		"actividades_economicas": "actividad_es_economica_s", "comprobantes_impresion": "comprobantes_de_pago_c_aut_de_impresion_f_806_u_816",
		"sistema_emision_electronica": "sistema_de_emision_electronica", "padrones": "padrones",
	} {
		if raw, ok := data[source]; ok {
			var values []string
			if json.Unmarshal(raw, &values) != nil || values == nil {
				return nil
			}
			ficha[target] = values
		}
	}
	// The portal shows electronic vouchers as one text field; the gateway
	// separates the voucher types into an array.
	if raw, ok := data["comprobantes_electronicos"]; ok {
		var values []string
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return nil
		}
		ficha["comprobantes_electronicos"] = strings.Join(values, ", ")
	}
	return ficha
}

// Each entry describes a table's row fields in output order. Multiple tables
// require all of their named arrays, even when an individual array is empty.
var gatewayTableFields = map[string][]struct{ group, alias, fields string }{
	"getinfHis": {
		{"baja_razon_social", "razon_social_anteriores", "nombre fecha_baja"},
		{"condicion_contribuyente", "condicion_anteriores", "condicion fecha_desde fecha_hasta"},
		{"domicilio_fiscal", "direccion_anteriores", "direccion fecha_baja"},
	},
	"getCantTrab": {{"", "", "periodo trabajadores pensionistas prestadores"}},
	"getLocAnex":  {{"", "", "codigo tipo direccion actividad departamento provincia distrito"}},
	"getActPro":   {{"", "", "nro_acta fecha lugar infraccion descripcion nro_ri_roz tipo_ri_roz acta_reconocimiento"}},
	"getActCPF": {
		{"facturas_autorizadas", "facturas_autorizadas", "nro_autorizacion fecha_autorizacion comprobante serie del al"},
		{"facturas_baja", "facturas_baja", "nro_orden fecha_baja comprobante serie del al"},
	},
	"getRepLeg": {{"", "", "tipo_doc nro_doc nombre cargo fecha_desde"}},
}

func gatewayTables(action string, raw json.RawMessage, normalized bool) ([]table, bool) {
	switch action {
	case "getReactivaPeru", "getPGarantiaCOVID19":
		var obj map[string]string
		if json.Unmarshal(raw, &obj) != nil {
			return nil, false
		}
		answer := obj["tiene_deuda"]
		if normalized {
			answer = obj["tiene_deuda_mayor_1_uit"]
		}
		if !slices.Contains([]string{"si", "no"}, fieldKey(answer)) ||
			!strings.Contains(fieldKey(obj["mensaje"]), "deuda_en_cobranza_coactiva_mayor_a_una_1_uit") {
			return nil, false
		}
		for part := range strings.SplitSeq(obj["mensaje"], "|") {
			if value := fieldKey(part); (value == "si" || value == "no") && value != fieldKey(answer) {
				return nil, false
			}
		}
		return []table{{Columns: []string{"Tiene deuda mayor a 1 UIT", "Detalle"}, Rows: [][]string{{answer, obj["mensaje"]}}}}, true
	case "getInfoDC", "getInfoOT":
		var message string
		if normalized && action == "getInfoDC" {
			var obj map[string]string
			if json.Unmarshal(raw, &obj) != nil {
				return nil, false
			}
			message = obj["mensaje"]
			if answer, supplied := obj["tiene_deuda"]; supplied && fieldKey(answer) != "no" {
				return nil, false
			}
		} else if json.Unmarshal(raw, &message) != nil {
			return nil, false
		}
		negative := "no_se_ha_remitido_deuda_en_cobranza_coactiva_que_corresponda_al_contribuyente_consultado"
		if action == "getInfoOT" {
			negative = "no_se_ha_remitido_periodos_omisos_en_los_ultimos_5_anos_a_la_presentacion_que_correspondan_al_contribuyente_consultado"
		}
		// The gateway strips markup and collapses whitespace for these two
		// sections. Only the official negative message survives unambiguously;
		// headers or tax terms in prose do not establish a positive record.
		if fieldKey(message) != negative {
			return nil, false
		}
		return []table{{Columns: []string{"Mensaje"}, Rows: [][]string{{message}}}}, true
	}

	tables := []table{}
	var groups map[string]json.RawMessage
	for _, schema := range gatewayTableFields[action] {
		source := raw
		if schema.group != "" {
			if groups == nil && json.Unmarshal(raw, &groups) != nil {
				return nil, false
			}
			key := schema.group
			if normalized {
				key = schema.alias
			}
			source = groups[key]
		}
		var rows []map[string]*string
		if json.Unmarshal(source, &rows) != nil || rows == nil {
			return nil, false
		}
		t := table{Columns: strings.Fields(schema.fields)}
		for _, row := range rows {
			cells := make([]string, len(t.Columns))
			for i, key := range t.Columns {
				if action == "getRepLeg" && normalized {
					switch key {
					case "nro_doc":
						key = "documento"
					case "tipo_doc":
						key = "tipo_documento"
					}
				}
				if row[key] == nil {
					return nil, false
				}
				cells[i] = *row[key]
			}
			if fieldKey(strings.Join(cells, " ")) == "" {
				return nil, false
			}
			if detailEmpty(cells[0]) && strings.Trim(strings.Join(cells[1:], ""), "- ") == "" {
				continue
			}
			t.Rows = append(t.Rows, cells)
		}
		if len(t.Rows) > 0 {
			tables = append(tables, t)
		}
	}
	return tables, true
}
