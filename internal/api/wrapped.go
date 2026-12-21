package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const wrappedLimit = 64 * 1024 * 1024

func wrappedRead(root *os.Root, path string, limit int64) ([]byte, error) {
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("file too large")
	}
	return b, err
}

func wrappedSnapshot(root *os.Root, at int64) ([]byte, error) {
	world := "world"
	if b, err := wrappedRead(root, "server.properties", 1<<20); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "level-name" {
				world = strings.TrimSpace(v)
			}
		}
	}
	if !filepath.IsLocal(world) {
		return nil, fmt.Errorf("invalid world path")
	}
	var dir string
	for _, candidate := range []string{filepath.Join(world, "players", "stats"), filepath.Join(world, "stats")} {
		if info, err := root.Stat(candidate); err == nil && info.IsDir() {
			dir = candidate
			break
		}
	}
	if dir == "" {
		return nil, fmt.Errorf("Minecraft statistics folder not found")
	}
	names := map[string]string{}
	if b, err := wrappedRead(root, "usercache.json", 16<<20); err == nil {
		var users []struct {
			UUID string `json:"uuid"`
			Name string `json:"name"`
		}
		if json.Unmarshal(b, &users) == nil {
			for _, u := range users {
				names[u.UUID] = u.Name
			}
		}
	}
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var body bytes.Buffer
	gz := gzip.NewWriter(&body)
	enc := json.NewEncoder(gz)
	if err = enc.Encode(map[string]any{"v": 1, "snapshot_at": at, "source": "hivepanel"}); err != nil {
		return nil, err
	}
	count := 0
	for {
		entries, e := f.ReadDir(128)
		for _, entry := range entries {
			name := entry.Name()
			if entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(name, ".json") {
				continue
			}
			id := strings.TrimSuffix(name, ".json")
			if _, e := uuid.Parse(id); e != nil {
				continue
			}
			b, e := wrappedRead(root, filepath.Join(dir, name), 8<<20)
			if e != nil {
				return nil, e
			}
			var raw map[string]json.RawMessage
			if e = json.Unmarshal(b, &raw); e != nil {
				return nil, e
			}
			counters := map[string]int64{}
			if stats, ok := raw["stats"]; ok {
				var categories map[string]map[string]int64
				if e = json.Unmarshal(stats, &categories); e != nil {
					return nil, e
				}
				for category, values := range categories {
					for stat, value := range values {
						if value > 0 {
							counters[strings.TrimPrefix(category, "minecraft:")+"/"+strings.TrimPrefix(stat, "minecraft:")] = value
						}
					}
				}
			} else {
				for key, value := range raw {
					if strings.HasPrefix(key, "stat.") {
						var n int64
						if json.Unmarshal(value, &n) == nil && n > 0 {
							counters[key] = n
						}
					}
				}
			}
			row := map[string]any{"u": id, "c": counters}
			if names[id] != "" {
				row["n"] = names[id]
			}
			if e = enc.Encode(row); e != nil {
				return nil, e
			}
			count++
			if body.Len() > wrappedLimit {
				return nil, fmt.Errorf("snapshot exceeds upload limit")
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
	}
	if count == 0 {
		return nil, fmt.Errorf("no player statistics found")
	}
	if err = gz.Close(); err != nil {
		return nil, err
	}
	if body.Len() > wrappedLimit {
		return nil, fmt.Errorf("snapshot exceeds upload limit")
	}
	return body.Bytes(), nil
}

func (h *Handler) WrappedUpload(w http.ResponseWriter, r *http.Request) {
	c, ok := h.Manager.Get(r.PathValue("id"))
	if !ok {
		writeJSONStatus(w, 404, map[string]string{"message": "Cell not found"})
		return
	}
	var input struct {
		Key string `json:"upload_key"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	if json.NewDecoder(r.Body).Decode(&input) != nil || !strings.HasPrefix(input.Key, "wgg_live_") {
		writeJSONStatus(w, 422, map[string]string{"message": "Invalid upload key"})
		return
	}
	root, err := os.OpenRoot(c.Dir)
	if err != nil {
		writeJSONStatus(w, 422, map[string]string{"message": "Cell storage unavailable"})
		return
	}
	defer root.Close()
	body, err := wrappedSnapshot(root, time.Now().Unix())
	if err != nil {
		writeJSONStatus(w, 422, map[string]string{"message": "Unable to collect Minecraft statistics"})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://wrapped.gg/v1/snapshots", bytes.NewReader(body))
	if err != nil {
		return
	}
	sum := sha256.Sum256(body)
	req.Header.Set("Authorization", "Bearer "+input.Key)
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Idempotency-Key", hex.EncodeToString(sum[:]))
	req.Header.Set("X-Wrapped-Source", "hivepanel")
	client := &http.Client{Timeout: 120 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		writeJSONStatus(w, 502, map[string]string{"message": "Wrapped upload unavailable"})
		return
	}
	defer res.Body.Close()
	var result map[string]any
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&result) != nil || res.StatusCode != 201 {
		writeJSONStatus(w, 502, map[string]string{"message": fmt.Sprintf("Wrapped upload rejected (%d)", res.StatusCode)})
		return
	}
	writeJSON(w, map[string]any{"snapshot_id": result["snapshot_id"]})
}
