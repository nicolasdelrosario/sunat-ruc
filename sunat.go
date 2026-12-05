package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const publicSUNATURL = "https://e-consultaruc.sunat.gob.pe/cl-ti-itmrconsruc/FrameCriterioBusquedaWeb.jsp"

const (
	sunatRetryDelay   = 200 * time.Millisecond
	sunatDefaultPause = 30 * time.Second
)

var sunatSections = []struct {
	key, action, heading string
}{
	{"ficha", "", ""},
	{"historico", "getinfHis", "histor"},
	{"trabajadores", "getCantTrab", "trabajadores"},
	{"reactiva_peru", "getReactivaPeru", "reactiva_peru"},
	{"locales_anexos", "getLocAnex", "anexos"},
	{"deuda_coactiva", "getInfoDC", "coactiva"},
	{"actas_probatorias", "getActPro", "actas_probatorias"},
	{"garantias_covid19", "getPGarantiaCOVID19", "garantia"},
	{"otros_tributos", "getInfoOT", "tributos"},
	{"facturas_fisicas", "getActCPF", "comprobantes"},
	{"representantes_legales", "getRepLeg", "representantes_legales"},
}

type sunatResult struct {
	sections   map[string]detail
	absent     bool
	pauseUntil time.Time
	stage      string
	failure    string
	httpStatus int
}

func (r sunatResult) failed(stage, reason string, status int) sunatResult {
	r.stage, r.failure, r.httpStatus = stage, reason, status
	return r
}

func sunatOnline(address string, transport http.RoundTripper, retries int) func(context.Context, string) sunatResult {
	return func(ctx context.Context, ruc string) sunatResult {
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Transport: transport, Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || !sameOrigin(via[0].URL, req.URL) {
				return errors.New("redirección fuera del portal de consulta")
			}
			return nil
		}}
		remaining := retries
		fetch := func(call func() (*html.Node, *url.URL, error)) (*html.Node, *url.URL, error) {
			for {
				page, address, err := call()
				if remaining <= 0 || ctx.Err() != nil || !retryableSUNAT(err) {
					return page, address, err
				}
				if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= sunatRetryDelay {
					return page, address, err
				}
				select {
				case <-ctx.Done():
					return page, address, err
				case <-time.After(sunatRetryDelay):
				}
				if ctx.Err() != nil {
					return page, address, err
				}
				remaining--
			}
		}
		entry, pageURL, err := fetch(func() (*html.Node, *url.URL, error) {
			return getHTML(ctx, client, address)
		})
		var result sunatResult
		if issue := result.checkResponse("entrada", entry, pageURL, err); issue.failure != "" {
			return issue
		}
		form, target, values, ok := lookupForm(entry, pageURL, ruc)
		if !ok {
			return result.failed("formulario", "formulario_invalido", http.StatusOK)
		}
		method := strings.ToUpper(attr(form, "method"))
		if method == "" {
			method = http.MethodGet
		}
		if method != http.MethodGet && method != http.MethodPost {
			return result.failed("formulario", "formulario_invalido", http.StatusOK)
		}
		main, resultURL, err := fetch(func() (*html.Node, *url.URL, error) {
			return submitHTML(ctx, client, method, target, values, pageURL)
		})
		if issue := result.checkResponse("ficha", main, resultURL, err); issue.failure != "" {
			return issue
		}
		if !matchesLabeledRUC(main, ruc) {
			return result.failed("ficha", "ruc_distinto", http.StatusOK)
		}
		ficha := parseFicha(main, ruc)
		if ficha == nil {
			if !labeledRUC.MatchString(nodeText(main)) && explicitNoMatch(main) {
				return sunatResult{absent: true}
			}
			return result.failed("ficha", "contenido_invalido", http.StatusOK)
		}
		result.sections = map[string]detail{
			"ficha": {Status: "disponible", FetchedAt: time.Now().UTC(), Data: ficha},
		}
		for _, section := range sunatSections[1:] {
			if err := ctx.Err(); err != nil {
				return result.checkResponse(section.key, nil, nil, err)
			}
			control := actionControl(main, section.action)
			if control == nil {
				return result.failed(section.key, "control_ausente", http.StatusOK)
			}
			parameters := hiddenValues(form)
			actionMethod, actionURL := method, target
			if actionForm := ownerForm(main, control); actionForm != nil {
				for key, items := range hiddenValues(actionForm) {
					parameters[key] = items
				}
				if href := attr(actionForm, "action"); href != "" {
					resolved, err := resultURL.Parse(href)
					if err != nil || !sameOrigin(resultURL, resolved) {
						return result.failed(section.key, "formulario_invalido", http.StatusOK)
					}
					actionURL = resolved
				}
				if m := attr(actionForm, "method"); m != "" {
					actionMethod = strings.ToUpper(m)
				}
			}
			if actionMethod != http.MethodGet && actionMethod != http.MethodPost {
				return result.failed(section.key, "formulario_invalido", http.StatusOK)
			}
			parameters.Set("accion", section.action)
			parameters.Set("nroRuc", ruc)
			parameters.Set("desRuc", ficha["razon_social"].(string))
			page, sectionURL, err := fetch(func() (*html.Node, *url.URL, error) {
				return submitHTML(ctx, client, actionMethod, actionURL, parameters, resultURL)
			})
			if issue := result.checkResponse(section.key, page, sectionURL, err); issue.failure != "" {
				return issue
			}
			if !matchesLabeledRUC(page, ruc) {
				return result.failed(section.key, "ruc_distinto", http.StatusOK)
			}
			status, tables := parseSunatDetail(page, section.action)
			if status == "" {
				return result.failed(section.key, "contenido_invalido", http.StatusOK)
			}
			result.sections[section.key] = detail{Status: status, FetchedAt: time.Now().UTC(), Data: tables}
		}
		return result
	}
}

type portalHTTPError struct {
	status     int
	retryAfter string
	challenge  bool
}

func (e *portalHTTPError) Error() string {
	return fmt.Sprintf("portal HTTP %d", e.status)
}

func transientPortalStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func retryableSUNAT(err error) bool {
	if response, ok := errors.AsType[*portalHTTPError](err); ok {
		return !response.challenge && transientPortalStatus(response.status)
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return dns.IsTemporary || dns.IsTimeout
	}
	if issue, ok := errors.AsType[net.Error](err); ok && issue.Timeout() {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}

// Retain only categorical diagnostics. Upstream errors and URLs may contain the RUC.
func (r sunatResult) checkResponse(stage string, page *html.Node, responseURL *url.URL, err error) sunatResult {
	if response, ok := errors.AsType[*portalHTTPError](err); ok {
		if response.status == http.StatusTooManyRequests {
			r.pauseUntil = retryAfterTime(response.retryAfter, time.Now())
			return r.failed(stage, "limite", response.status)
		}
		if response.status == http.StatusForbidden || response.challenge {
			r.pauseUntil = time.Now().Add(sunatDefaultPause)
		}
		if response.challenge {
			return r.failed(stage, "verificacion", response.status)
		}
		return r.failed(stage, "http", response.status)
	}
	if err != nil {
		status, reason := 0, "transporte"
		if responseURL != nil {
			status, reason = http.StatusOK, "lectura"
		}
		if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
			reason = "timeout"
		} else if errors.Is(err, context.Canceled) {
			reason = "cancelado"
		}
		return r.failed(stage, reason, status)
	}
	if manualChallenge(page) {
		r.pauseUntil = time.Now().Add(sunatDefaultPause)
		return r.failed(stage, "verificacion", http.StatusOK)
	}
	if portalErrorPage(page) {
		return r.failed(stage, "pagina_error", http.StatusOK)
	}
	return r
}

func retryAfterTime(value string, now time.Time) time.Time {
	value = strings.TrimSpace(value)
	const maxDelay = time.Duration(math.MaxInt64)
	seconds, err := strconv.ParseUint(value, 10, 64)
	switch {
	case errors.Is(err, strconv.ErrRange) || err == nil && seconds > uint64(maxDelay/time.Second):
		return now.Add(maxDelay)
	case err == nil:
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if when, err := http.ParseTime(value); err == nil {
		if when.Before(now) {
			return now
		}
		return when
	}
	return now.Add(sunatDefaultPause)
}

func lookupForm(page *html.Node, pageURL *url.URL, ruc string) (*html.Node, *url.URL, url.Values, bool) {
	for _, form := range elements(page, "form") {
		for _, input := range elements(form, "input") {
			name := attr(input, "name")
			typ := strings.ToLower(attr(input, "type"))
			if name != "" && !disabledControl(input) && slices.Contains([]string{"", "text", "tel", "number", "search"}, typ) &&
				(name == "search1" || name == "nroRuc" || attr(input, "id") == "txtRuc") {
				values := formValues(form)
				values.Set(name, ruc)
				values.Set("nroRuc", ruc)
				values.Set("accion", "consPorRuc")
				target, err := pageURL.Parse(attr(form, "action"))
				if err == nil && sameOrigin(pageURL, target) {
					return form, target, values, true
				}
			}
		}
	}
	return nil, nil, nil, false
}

func formValues(form *html.Node) url.Values {
	values := make(url.Values)
	for _, control := range elements(form, "input", "select", "textarea") {
		name := attr(control, "name")
		if name == "" || disabledControl(control) {
			continue
		}
		switch control.Data {
		case "select":
			var chosen *html.Node
			multiple := hasAttr(control, "multiple")
			for _, option := range elements(control, "option") {
				if disabledControl(option) {
					continue
				}
				selected := hasAttr(option, "selected")
				if chosen == nil || selected {
					chosen = option
				}
				if multiple && selected {
					values.Add(name, optionValue(option))
				}
			}
			if !multiple && chosen != nil {
				values.Add(name, optionValue(chosen))
			}
		case "textarea":
			var value string
			if control.FirstChild != nil {
				value = control.FirstChild.Data
			}
			values.Add(name, value)
		case "input":
			value := attr(control, "value")
			switch strings.ToLower(attr(control, "type")) {
			case "submit", "reset", "file", "button", "image":
				continue
			case "radio", "checkbox":
				if !hasAttr(control, "checked") {
					continue
				}
				if !hasAttr(control, "value") {
					value = "on"
				}
			}
			values.Add(name, value)
		}
	}
	return values
}

func optionValue(option *html.Node) string {
	if hasAttr(option, "value") {
		return attr(option, "value")
	}
	return nodeText(option)
}

func disabledControl(node *html.Node) bool {
	for current := node; current != nil; current = current.Parent {
		if (current == node || current.Data == "fieldset" || current.Data == "optgroup") && hasAttr(current, "disabled") {
			return true
		}
	}
	return false
}

func hiddenValues(form *html.Node) url.Values {
	values := make(url.Values)
	for _, input := range elements(form, "input") {
		if name := attr(input, "name"); name != "" && strings.EqualFold(attr(input, "type"), "hidden") && !disabledControl(input) {
			values.Add(name, attr(input, "value"))
		}
	}
	return values
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host) && b.User == nil
}

var actionIdentifier = regexp.MustCompile(`[A-Za-z0-9_]+`)

func actionControl(page *html.Node, action string) *html.Node {
	for _, node := range elements(page, "button", "a", "input") {
		if disabledControl(node) || hiddenNode(node) {
			continue
		}
		if node.Data == "input" && !slices.Contains([]string{"button", "submit", "image"}, strings.ToLower(attr(node, "type"))) {
			continue
		}
		for _, key := range []string{"onclick", "href", "value"} {
			if slices.Contains(actionIdentifier.FindAllString(attr(node, key), -1), action) {
				return node
			}
		}
	}
	return nil
}

func hiddenNode(node *html.Node) bool {
	for current := node; current != nil; current = current.Parent {
		if current.Data == "template" || hasAttr(current, "hidden") || hasAttr(current, "inert") {
			return true
		}
	}
	return false
}

func ownerForm(page, control *html.Node) *html.Node {
	if id := attr(control, "form"); id != "" {
		for _, form := range elements(page, "form") {
			if attr(form, "id") == id {
				return form
			}
		}
		return nil
	}
	for parent := control.Parent; parent != nil; parent = parent.Parent {
		if parent.Data == "form" {
			return parent
		}
	}
	return nil
}

var lookupCaptchaAction = regexp.MustCompile(`\bgrecaptcha\.execute\(\s*[^,()]+,\s*\{\s*action\s*:\s*["']consultaRUC01["']\s*\}`)

func manualChallenge(page *html.Node) bool {
	for _, script := range elements(page, "script") {
		if code := script.FirstChild; code != nil && strings.Contains(code.Data, "getTokenCaptcha3();") && lookupCaptchaAction.MatchString(code.Data) {
			return true
		}
	}
	for _, node := range elements(page, "iframe", "input", "textarea", "div", "img") {
		for _, key := range []string{"id", "name", "class", "src"} {
			value := strings.ToLower(attr(node, key))
			if strings.Contains(value, "captcha") || strings.Contains(value, "turnstile") {
				return true
			}
		}
	}
	text := fieldKey(nodeText(page))
	return strings.Contains(text, "verifica_que_eres_humano") || strings.Contains(text, "verifique_que_no_es_un_robot") ||
		strings.Contains(text, "verify_you_are_human") || strings.Contains(text, "verify_that_you_are_human")
}

var (
	fichaIdentity = regexp.MustCompile(`^([0-9]{11})\s*-\s*(\S.*)$`)
	labeledRUC    = regexp.MustCompile(`(?i)\bruc\s*:\s*([0-9]{11})\b`)
)

func matchesLabeledRUC(page *html.Node, ruc string) bool {
	for _, match := range labeledRUC.FindAllStringSubmatch(nodeText(page), -1) {
		if match[1] != ruc {
			return false
		}
	}
	return true
}

type fichaField struct {
	key  string
	text []string
	rows []string
}

func fichaFields(item *html.Node) []fichaField {
	var fields []fichaField
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n.Type == html.TextNode {
			if len(fields) > 0 {
				field := &fields[len(fields)-1]
				field.text = append(field.text, strings.Fields(n.Data)...)
			}
			return
		}
		if n.Type != html.ElementNode || hasAttr(n, "hidden") {
			return
		}
		if n != item && slices.Contains(strings.Fields(attr(n, "class")), "list-group-item") {
			return
		}
		switch n.Data {
		case "script", "style", "template", "button":
			return
		case "h4", "h5", "label", "dt":
			label := nodeText(n)
			if len(fields) == 0 || strings.HasSuffix(label, ":") || n.Data == "label" || n.Data == "dt" {
				fields = append(fields, fichaField{key: fieldKey(label)})
				return
			}
		case "tr":
			if len(fields) > 0 {
				if row := nodeText(n); row != "" {
					field := &fields[len(fields)-1]
					field.rows = append(field.rows, row)
				}
			}
			return
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(item)
	return fields
}

func parseFicha(page *html.Node, ruc string) map[string]any {
	data := make(map[string]any)
	for _, item := range elements(page, "li", "div", "section") {
		if !slices.Contains(strings.Fields(attr(item, "class")), "list-group-item") {
			continue
		}
		for _, field := range fichaFields(item) {
			key := field.key
			if key == "tipo_de_contribuyente" {
				key = "tipo_contribuyente"
			}
			value := strings.Join(field.text, " ")
			switch key {
			case "", "ruc", "razon_social":
				continue
			case "numero_de_ruc":
				match := fichaIdentity.FindStringSubmatch(value)
				if match == nil || match[1] != ruc || data["ruc"] != nil {
					return nil
				}
				data["ruc"] = ruc
				data["razon_social"] = match[2]
			default:
				if len(field.rows) > 0 {
					data[key] = field.rows
				} else if value != "" && (value != "-" || key == "domicilio_fiscal") {
					data[key] = value
				}
			}
		}
	}
	if !validFicha(data, ruc) {
		return nil
	}
	return data
}

func validFicha(data map[string]any, ruc string) bool {
	if data["ruc"] != ruc {
		return false
	}
	for _, key := range []string{"razon_social", "tipo_contribuyente", "estado_del_contribuyente", "condicion_del_contribuyente", "domicilio_fiscal"} {
		value, _ := data[key].(string)
		if strings.TrimSpace(value) == "" || (key != "domicilio_fiscal" && strings.TrimSpace(value) == "-") {
			return false
		}
	}
	return true
}

func portalErrorPage(page *html.Node) bool {
	for _, title := range elements(page, "title") {
		switch fieldKey(nodeText(title)) {
		case "pagina_de_error", "error", "access_denied", "just_a_moment":
			return true
		}
	}
	text := fieldKey(nodeText(page))
	return strings.Contains(text, "surgieron_problemas_al_procesar_la_consulta") ||
		strings.Contains(text, "la_aplicacion_ha_retornado_el_siguiente_problema")
}

func explicitNoMatch(page *html.Node) bool {
	for _, node := range elements(page, "div", "p", "h3", "h4") {
		if !strings.Contains(strings.ToLower(attr(node, "class")), "alert") && node.Data == "div" {
			continue
		}
		text := fieldKey(nodeText(node))
		if text == "no_se_encontraron_resultados" || text == "el_numero_de_ruc_no_existe" || text == "el_numero_de_ruc_consultado_no_existe" {
			return true
		}
	}
	return false
}

type table struct {
	Columns []string   `json:"columnas"`
	Rows    [][]string `json:"filas"`
}

func submitHTML(ctx context.Context, client *http.Client, method string, target *url.URL, form url.Values, referer *url.URL) (*html.Node, *url.URL, error) {
	var body io.Reader
	address := *target
	switch method {
	case http.MethodGet:
		parameters := target.Query()
		for key, values := range form {
			parameters[key] = values
		}
		address.RawQuery = parameters.Encode()
	case http.MethodPost:
		body = strings.NewReader(form.Encode())
	default:
		return nil, nil, errors.New("método de formulario desconocido")
	}
	req, err := http.NewRequestWithContext(ctx, method, address.String(), body)
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", referer.Scheme+"://"+referer.Host)
	}
	req.Header.Set("Referer", referer.String())
	return readHTML(client, req)
}

func getHTML(ctx context.Context, client *http.Client, address string) (*html.Node, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, err
	}
	return readHTML(client, req)
}

func readHTML(client *http.Client, req *http.Request) (*html.Node, *url.URL, error) {
	req.Header.Set("User-Agent", "sunat-ruc/1.0 (consulta interna)")
	req.Header.Set("Accept", "text/html")
	response, err := client.Do(req)
	if err != nil {
		if response != nil { // Redirect refused by CheckRedirect.
			return nil, nil, &portalHTTPError{status: response.StatusCode}
		}
		return nil, nil, err
	}
	defer response.Body.Close()
	challenge := strings.EqualFold(response.Header.Get("Cf-Mitigated"), "challenge")
	if response.StatusCode != http.StatusOK || challenge {
		issue := &portalHTTPError{
			status:     response.StatusCode,
			retryAfter: response.Header.Get("Retry-After"),
			challenge:  challenge,
		}
		if !issue.challenge && transientPortalStatus(issue.status) {
			page, err := parsePortalHTML(response)
			issue.challenge = err == nil && manualChallenge(page)
		}
		return nil, nil, issue
	}
	page, err := parsePortalHTML(response)
	return page, response.Request.URL, err
}

func parsePortalHTML(response *http.Response) (*html.Node, error) {
	const maxHTML = 2 << 20
	limit := &io.LimitedReader{R: response.Body, N: maxHTML + 1}
	decoded, err := charset.NewReader(limit, response.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	page, err := html.Parse(decoded)
	if limit.N == 0 {
		return nil, errors.New("HTML del portal demasiado grande")
	}
	return page, err
}

func elements(root *html.Node, names ...string) []*html.Node {
	var result []*html.Node
	for node := range root.Descendants() {
		if node.Type == html.ElementNode && slices.Contains(names, node.Data) {
			result = append(result, node)
		}
	}
	return result
}

func attr(node *html.Node, key string) string {
	for _, attribute := range node.Attr {
		if attribute.Key == key {
			return attribute.Val
		}
	}
	return ""
}

func hasAttr(node *html.Node, key string) bool {
	return slices.ContainsFunc(node.Attr, func(a html.Attribute) bool { return a.Key == key })
}

func nodeText(node *html.Node) string {
	var words []string
	var walk func(*html.Node)
	walk = func(current *html.Node) {
		if current.Type == html.TextNode {
			words = append(words, strings.Fields(current.Data)...)
		}
		if current.Data == "script" || current.Data == "style" {
			return
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.Join(words, " ")
}

var (
	unaccent  = strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n")
	separator = regexp.MustCompile(`[^a-z0-9]+`)
)

func fieldKey(value string) string {
	return strings.Trim(separator.ReplaceAllString(unaccent.Replace(strings.ToLower(value)), "_"), "_")
}
