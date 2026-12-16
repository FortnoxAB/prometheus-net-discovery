package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func inc(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]++
		if ip[j] > 0 {
			break
		}
	}
}

func getFirst(s []string) string {
	for _, v := range s {
		return v
	}
	return ""
}

var dialer = &net.Dialer{
	Timeout:   3 * time.Second,
	KeepAlive: 30 * time.Second,
}
var client = &http.Client{
	Transport: &http.Transport{
		// 	TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // #nosec only cockroach at the moment
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       10 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

func checkExporterExporter(parentCtx context.Context, host, port string) ([]string, error) {
	u := fmt.Sprintf("http://%s", net.JoinHostPort(host, port))
	ctx, cancel := context.WithTimeout(parentCtx, time.Second*3)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error http get %s: %w", u, err)
	}

	defer resp.Body.Close()
	var anyJSON map[string]interface{}
	err = json.NewDecoder(resp.Body).Decode(&anyJSON)
	if err != nil {
		return nil, fmt.Errorf("error decoding json body: %w", err)
	}

	exporters := make([]string, len(anyJSON))
	i := 0
	for k := range anyJSON {
		exporters[i] = k
		i++
	}

	return exporters, nil
}

// writeJSON writes v as indented JSON to path. It writes to a temp file in
// the same directory and then renames it over path, so readers see either
// the old file or the new file, never a partial one.
func writeJSON(path string, v any) error {
	// The temp name must not end in .json: file_sd and DELETE /api/hosts glob *.json.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename

	encoder := json.NewEncoder(tmp)
	encoder.SetIndent("", "\t")
	if err := encoder.Encode(v); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil { // CreateTemp uses 0600
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
