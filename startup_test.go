package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestLoadAPIToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api-token")
	if _, err := loadAPIToken(dir, "", false); err == nil {
		t.Fatal("leer el token antes del arranque debería fallar")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("solo el arranque debe crear el token: %v", err)
	}
	first, err := loadAPIToken(dir, "", true)
	if err != nil || len(first) != 64 {
		t.Fatalf("token generado inválido: longitud %d, error %v", len(first), err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("permisos del token %o, esperados 0600", info.Mode().Perm())
	}
	const configured = "token-explicito-de-prueba"
	if got, err := loadAPIToken(dir, configured, true); err != nil || got != configured {
		t.Fatalf("el token configurado debe tener prioridad: %v", err)
	}
	if _, err := loadAPIToken(dir, "corto", true); err == nil {
		t.Fatal("un token configurado muy corto debe fallar")
	}
	for _, create := range []bool{false, true} {
		if got, err := loadAPIToken(dir, "", create); err != nil || got != first {
			t.Fatalf("el token persistido debe mantenerse: %v", err)
		}
	}
}

func TestConcurrentAPIToken(t *testing.T) {
	dir := t.TempDir()
	var results [8]struct {
		token string
		err   error
	}
	var group sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		group.Go(func() {
			<-start
			results[i].token, results[i].err = loadAPIToken(dir, "", true)
		})
	}
	close(start)
	group.Wait()
	for i, result := range results {
		if result.err != nil || len(result.token) != 64 || result.token != results[0].token {
			t.Fatalf("los arranques deben compartir un token completo: resultado %d, error %v", i, result.err)
		}
	}
}
