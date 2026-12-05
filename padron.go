package main

import (
	"archive/zip"
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	_ "modernc.org/sqlite"
)

const publicPadronURL = "https://www.sunat.gob.pe/descargaPRR/mrc137_padron_reducido.html"
const mainArchive = "padron_reducido_ruc.zip"
const annexArchive = "padron_reducido_local_anexo.zip"

type taxpayer struct {
	Name      string              `json:"razon_social"`
	Status    string              `json:"estado"`
	Condition string              `json:"condicion"`
	Ubigeo    string              `json:"ubigeo,omitempty"`
	Address   map[string]string   `json:"domicilio_fiscal"`
	Annexes   []map[string]string `json:"locales_anexos"`
}

type snapshot struct {
	Version   string    `json:"version"`
	Date      string    `json:"fecha,omitempty"`
	LoadedAt  time.Time `json:"importado_en"`
	Taxpayers int       `json:"contribuyentes"`
	Annexes   int       `json:"locales_anexos"`
	Skipped   int       `json:"identificadores_omitidos"`
	Duplicate int       `json:"rucs_duplicados"`
}

type padron struct {
	dir     string
	mu      sync.RWMutex
	db      *sql.DB
	current *snapshot
	state   string
}

func openPadron(ctx context.Context, dir string) *padron {
	p := &padron{dir: dir, state: "pendiente"}
	path := p.path()
	if _, err := os.Stat(path); err == nil {
		if db, snap, err := readSnapshot(ctx, path); err == nil {
			p.db, p.current, p.state = db, snap, "listo"
		} else {
			log.Printf("Padrón local: %v", err)
		}
	}
	return p
}

func (p *padron) path() string { return filepath.Join(p.dir, "padron.sqlite") }

func (p *padron) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.db != nil {
		p.db.Close()
	}
}

func (p *padron) status() (*snapshot, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.current, p.state
}

func (p *padron) setState(state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state = state
}

func (p *padron) lookup(ctx context.Context, ruc string) (*taxpayer, *snapshot, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.db == nil {
		return nil, nil, nil
	}
	var item taxpayer
	var address string
	err := p.db.QueryRowContext(ctx, "SELECT name, status, condition, ubigeo, address FROM taxpayer WHERE ruc = ?", ruc).
		Scan(&item.Name, &item.Status, &item.Condition, &item.Ubigeo, &address)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, p.current, nil
	}
	if err != nil {
		return nil, nil, err
	}
	item.Address = make(map[string]string)
	if components := strings.Split(address, "|"); len(components) > len(addressKeys) {
		item.Address["sin_desglosar"] = address
	} else {
		for i, value := range components {
			if value != "" {
				item.Address[addressKeys[i]] = value
			}
		}
	}
	rows, err := p.db.QueryContext(ctx, "SELECT data FROM annex WHERE ruc = ? ORDER BY rowid", ruc)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	item.Annexes = make([]map[string]string, 0)
	for rows.Next() {
		var data []byte
		var annex map[string]string
		if err := rows.Scan(&data); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(data, &annex); err != nil {
			return nil, nil, err
		}
		item.Annexes = append(item.Annexes, annex)
	}
	return &item, p.current, rows.Err()
}

func readSnapshot(ctx context.Context, path string) (*sql.DB, *snapshot, error) {
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(8)
	var data []byte
	var snap snapshot
	if err = db.QueryRowContext(ctx, "SELECT data FROM snapshot").Scan(&data); err == nil {
		err = json.Unmarshal(data, &snap)
	}
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, &snap, nil
}

func (p *padron) refresh(ctx context.Context, dir, index string) {
	for ctx.Err() == nil {
		p.setState("importando")
		delay := 24 * time.Hour
		if err := p.update(ctx, dir, index); err != nil {
			p.setState("error")
			log.Printf("Actualizar padrón: %v", err)
			delay = 15 * time.Minute
		} else {
			p.setState("listo")
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func (p *padron) update(ctx context.Context, dir, index string) error {
	current, _ := p.status()
	client := &http.Client{Timeout: 30 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !officialPadronURL(req.URL) {
			return errors.New("redirección fuera del sitio oficial del padrón")
		}
		return nil
	}}
	var archives [2]string
	var snap snapshot
	var err error
	if dir != "" {
		archives = [2]string{filepath.Join(dir, mainArchive), filepath.Join(dir, annexArchive)}
		snap.Version = "local"
		for _, path := range archives {
			file, err := os.Stat(path)
			if err != nil {
				return err
			}
			snap.Version += fmt.Sprintf(":%d:%d", file.ModTime().UnixNano(), file.Size())
		}
	} else {
		archives, snap.Date, err = padronLinks(ctx, client, index)
		if err != nil {
			return err
		}
		snap.Version = "sunat:" + snap.Date
	}
	if current != nil && (current.Version == snap.Version || (snap.Date != "" && snap.Date < current.Date)) {
		return nil
	}
	if dir == "" {
		for i, remote := range archives {
			archives[i], err = downloadArchive(ctx, client, p.dir, remote)
			if err != nil {
				return err
			}
			defer os.Remove(archives[i])
		}
	}
	stage, err := os.CreateTemp(p.dir, "padron-build-*.sqlite")
	if err != nil {
		return err
	}
	stage.Close()
	defer os.Remove(stage.Name())
	if err := importSnapshot(ctx, stage.Name(), archives, &snap); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Block readers while exchanging the file so each reader uses just one version.
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := os.Rename(stage.Name(), p.path()); err != nil {
		return err
	}
	db, published, err := readSnapshot(context.WithoutCancel(ctx), p.path())
	if err != nil {
		return err
	}
	if p.db != nil {
		p.db.Close()
	}
	p.db, p.current = db, published
	log.Printf("Padrón importado version=%s contribuyentes=%d anexos=%d", snap.Version, snap.Taxpayers, snap.Annexes)
	return nil
}

var publishedDate = regexp.MustCompile(`\b[0-9]{2}/[0-9]{2}/[0-9]{4}\b`)

func padronLinks(ctx context.Context, client *http.Client, index string) ([2]string, string, error) {
	var archives [2]string
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	page, responseURL, err := getHTML(check, client, index)
	if err != nil {
		return archives, "", err
	}
	date, err := time.Parse("02/01/2006", publishedDate.FindString(nodeText(page)))
	if err != nil {
		return archives, "", errors.New("SUNAT no publicó una fecha de padrón reconocible")
	}
	for _, link := range elements(page, "a") {
		target, err := responseURL.Parse(attr(link, "href"))
		if err != nil {
			continue
		}
		if target.Scheme == "http" {
			target.Scheme = "https"
		}
		if !officialPadronURL(target) {
			continue
		}
		switch strings.ToLower(filepath.Base(target.Path)) {
		case mainArchive:
			archives[0] = target.String()
		case annexArchive:
			archives[1] = target.String()
		}
	}
	if archives[0] == "" || archives[1] == "" {
		return archives, "", errors.New("no se encontraron ambos ZIP del padrón")
	}
	return archives, date.Format(time.DateOnly), nil
}

func officialPadronURL(target *url.URL) bool {
	host := strings.ToLower(target.Hostname())
	return target.Scheme == "https" && target.User == nil &&
		(target.Port() == "" || target.Port() == "443") &&
		(host == "sunat.gob.pe" || strings.HasSuffix(host, ".sunat.gob.pe"))
}

func downloadArchive(ctx context.Context, client *http.Client, dir, address string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("descarga del padrón HTTP %d", response.StatusCode)
	}
	file, err := os.CreateTemp(dir, "padron-*.zip")
	if err != nil {
		return "", err
	}
	const maxArchive = 2 << 30
	n, err := io.Copy(file, io.LimitReader(response.Body, maxArchive+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n > maxArchive {
		err = errors.New("el ZIP excede el límite de 2 GiB")
	}
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

var addressKeys = []string{"tipo_de_via", "nombre_de_via", "codigo_de_zona", "tipo_de_zona", "numero", "interior", "lote", "departamento", "manzana", "kilometro"}

func importSnapshot(ctx context.Context, path string, archives [2]string, snap *snapshot) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// This file is disposable until both archives commit and the file is published.
	if _, err = db.ExecContext(ctx, `
		PRAGMA journal_mode = OFF;
		PRAGMA temp_store = FILE;
		PRAGMA cache_size = -65536;
		CREATE TABLE taxpayer (ruc TEXT PRIMARY KEY, name TEXT, status TEXT, condition TEXT, ubigeo TEXT, address TEXT) WITHOUT ROWID;
		CREATE TABLE annex (ruc TEXT, data BLOB);
		CREATE TABLE snapshot (data BLOB);
	`); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const batchSize = 128
	const columns = 6
	query := func(rows int) string {
		return "INSERT INTO taxpayer VALUES " + strings.Repeat("(?, ?, ?, ?, ?, ?),", rows-1) +
			"(?, ?, ?, ?, ?, ?) ON CONFLICT(ruc) DO NOTHING"
	}
	main, err := tx.PrepareContext(ctx, query(batchSize))
	if err != nil {
		return err
	}
	defer main.Close()
	batch := make([]any, 0, batchSize*columns)
	saveCount := func(result sql.Result, err error) error {
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		snap.Taxpayers += int(count)
		return err
	}
	total, err := readArchive(ctx, archives[0], &snap.Skipped, repairTaxpayer, func(fields []string) (func([]string) error, error) {
		keys := append([]string{"ruc", "nombre_o_razon_social", "estado_del_contribuyente", "condicion_de_domicilio", "ubigeo"}, addressKeys...)
		if strings.Join(fields, "|") != strings.Join(keys, "|") {
			return nil, errors.New("encabezado de contribuyentes no reconocido")
		}
		return func(values []string) error {
			for i := range values {
				values[i] = cleanField(values[i])
			}
			batch = append(batch, values[0], values[1], values[2], values[3], values[4], strings.Join(values[5:], "|"))
			if len(batch) == cap(batch) {
				err := saveCount(main.ExecContext(ctx, batch...))
				batch = batch[:0]
				return err
			}
			return nil
		}, nil
	})
	if err != nil || total == 0 {
		return fmt.Errorf("padrón de contribuyentes sin datos válidos (%d filas): %v", total, err)
	}
	if len(batch) > 0 {
		if err := saveCount(tx.ExecContext(ctx, query(len(batch)/columns), batch...)); err != nil {
			return errors.New("no se pudo importar el último lote de contribuyentes")
		}
	}
	snap.Duplicate = total - snap.Taxpayers
	annex, err := tx.PrepareContext(ctx, "INSERT INTO annex VALUES (?, ?)")
	if err != nil {
		return err
	}
	defer annex.Close()
	snap.Annexes, err = readArchive(ctx, archives[1], &snap.Skipped, nil, func(fields []string) (func([]string) error, error) {
		if len(fields) < 3 || !slices.Contains(fields, "ubigeo") {
			return nil, errors.New("encabezado de locales anexos no reconocido")
		}
		return func(values []string) error {
			data := make(map[string]string, len(fields)-1)
			for i, key := range fields[1:] {
				if value := cleanField(values[i+1]); value != "" && key != "" {
					data[key] = value
				}
			}
			raw, err := json.Marshal(data)
			if err != nil {
				return err
			}
			_, err = annex.ExecContext(ctx, values[0], raw)
			return err
		}, nil
	})
	if err != nil || snap.Annexes == 0 {
		return fmt.Errorf("padrón de locales anexos sin datos válidos (%d filas): %v", snap.Annexes, err)
	}
	if _, err := tx.ExecContext(ctx, "CREATE INDEX annex_ruc ON annex(ruc)"); err != nil {
		return err
	}
	snap.LoadedAt = time.Now().UTC()
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO snapshot VALUES (?)", data); err != nil {
		return err
	}
	return tx.Commit()
}

func readArchive(ctx context.Context, path string, skipped *int, repair func([]string, int) []string, prepare func([]string) (func([]string) error, error)) (int, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return 0, err
	}
	defer archive.Close()
	var source *zip.File
	for _, entry := range archive.File {
		if strings.EqualFold(filepath.Ext(entry.Name), ".txt") {
			if source != nil {
				return 0, errors.New("el ZIP contiene más de un TXT")
			}
			source = entry
		}
	}
	if source == nil || source.UncompressedSize64 > 8<<30 {
		return 0, errors.New("el ZIP debe contener un TXT de hasta 8 GiB")
	}
	file, err := source.Open()
	if err != nil {
		return 0, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() {
		return 0, errors.New("falta el encabezado del padrón")
	}
	latin1 := !utf8.Valid(scanner.Bytes())
	decoder := charmap.ISO8859_1.NewDecoder()
	decode := func(raw []byte) string {
		if latin1 || !utf8.Valid(raw) {
			raw, _ = decoder.Bytes(raw)
		}
		return strings.TrimSpace(string(raw))
	}
	fields := strings.Split(strings.TrimSuffix(decode(scanner.Bytes()), "|"), "|")
	for i := range fields {
		fields[i] = fieldKey(fields[i])
	}
	if len(fields) == 0 || fields[0] != "ruc" {
		return 0, errors.New("la primera columna del padrón debe ser RUC")
	}
	insert, err := prepare(fields)
	if err != nil {
		return 0, err
	}
	count := 0
	row := 1
	for scanner.Scan() {
		row++
		if err := ctx.Err(); err != nil {
			return count, err
		}
		if len(scanner.Bytes()) == 0 {
			continue
		}
		values := strings.Split(decode(scanner.Bytes()), "|")
		if len(values) > len(fields) && values[len(values)-1] == "" {
			values = values[:len(values)-1]
		}
		values[0] = strings.TrimSpace(values[0])
		if len(values) == len(fields) && !validRUC(values[0]) && maskedRUC.MatchString(values[0]) {
			*skipped += 1
			continue
		}
		if len(values) > len(fields) && repair != nil {
			values = repair(values, len(fields))
		} else if len(values) != len(fields) {
			values = nil
		}
		if len(values) == 0 || !validRUC(values[0]) {
			return count, fmt.Errorf("fila %d con formato inválido", row)
		}
		if err := insert(values); err != nil {
			// SQLite errors can include values from the source.
			return count, fmt.Errorf("no se pudo importar la fila %d", row)
		}
		count++
	}
	return count, scanner.Err()
}

var maskedRUC = regexp.MustCompile(`^[A-Za-z0-9]{11}$`)

func repairTaxpayer(fields []string, columns int) []string {
	// SUNAT occasionally includes an unescaped pipe in the name or the address.
	hasCore := func(status int) bool {
		state := cleanField(fields[status])
		condition := cleanField(fields[status+1])
		ubigeo := cleanField(fields[status+2])
		return (state == "ACTIVO" || strings.HasPrefix(state, "BAJA ") ||
			strings.HasPrefix(state, "SUSPENSION ") || strings.HasPrefix(state, "ANULACION ")) &&
			(strings.HasPrefix(condition, "HABIDO") ||
				strings.HasPrefix(condition, "NO ") || strings.HasPrefix(condition, "PENDIENTE")) &&
			(ubigeo == "" || (len(ubigeo) == 6 && strings.Trim(ubigeo, "0123456789") == ""))
	}
	if hasCore(2) {
		return fields
	}
	if status := 2 + len(fields) - columns; hasCore(status) {
		fields[1] = strings.Join(fields[1:status], "|")
		return append(fields[:2], fields[status:]...)
	}
	return nil
}

func cleanField(value string) string {
	value = strings.TrimSpace(value)
	if value == "-" {
		return ""
	}
	return value
}
