package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// shortcut: RESP covers GET and SET for the Compose Redis instance; switch to a client library for TLS, auth or pooling.
type redisCache struct {
	address string
}

// Only this namespace contains snapshots fetched exclusively from SUNAT.
const cachePrefix = "sunat-ruc:v3:"
const maxDetailSize = 8 << 20

func (c redisCache) read(ctx context.Context, ruc string) (cacheEntry, error) {
	var item cacheEntry
	raw, err := c.command(ctx, "GET", cachePrefix+ruc)
	if err != nil || raw == nil {
		return item, err
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		// A malformed cache entry is a miss; a new capture can replace it.
		return cacheEntry{}, nil
	}
	return item, nil
}

// Redis must restore the same table type that the portal parser produces.
func (d *detail) UnmarshalJSON(raw []byte) error {
	type fields detail
	var record struct {
		fields
		Data json.RawMessage `json:"datos"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return err
	}
	*d = detail(record.fields)
	if len(record.Data) == 0 {
		return nil
	}
	if record.Data[0] == '[' {
		var tables []table
		if err := json.Unmarshal(record.Data, &tables); err != nil {
			return err
		}
		d.Data = tables
		return nil
	}
	return json.Unmarshal(record.Data, &d.Data)
}

func (c redisCache) write(ctx context.Context, ruc string, item cacheEntry) error {
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if len(raw) > maxDetailSize {
		return errors.New("resultado de SUNAT demasiado grande")
	}
	ttl := staleTTL
	if !item.RetryAt.IsZero() {
		ttl = time.Until(item.RetryAt)
	}
	seconds := max(1, int((ttl+time.Second-1)/time.Second))
	_, err = c.command(ctx, "SET", cachePrefix+ruc, string(raw), "EX", strconv.Itoa(seconds))
	return err
}

func (c redisCache) command(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	var request strings.Builder
	fmt.Fprintf(&request, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&request, "$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := io.WriteString(conn, request.String()); err != nil {
		return nil, err
	}
	return redisReply(bufio.NewReader(conn))
}

func redisReply(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	header, ok := strings.CutSuffix(string(line), "\r\n")
	switch {
	case ok && header == "+OK":
		return nil, nil
	case ok && header == "$-1":
		return nil, nil
	case ok && strings.HasPrefix(header, "$"):
		size, err := strconv.Atoi(header[1:])
		if err != nil || size < 0 || size > maxDetailSize {
			return nil, errors.New("tamaño de respuesta Redis inválido")
		}
		data := make([]byte, size+2)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		if string(data[size:]) != "\r\n" {
			return nil, errors.New("respuesta Redis truncada")
		}
		return data[:size], nil
	default:
		return nil, errors.New("respuesta Redis inesperada")
	}
}
