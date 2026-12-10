package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	// An owner or repo name as GitHub allows it, never "." or "..": it becomes a path segment.
	chunkNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
	chunkNumberRe = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
)

// maxChunksFile bounds what one request reads: a document holds no code text, so even a huge PR is far below it.
const maxChunksFile = 32 << 20

// handlePRChunks serves the review runner's latest chunk document for one PR (RESULTS/OWNER/REPO/N/chunks/
// latest.json) with "stale": true when the head it chunked isn't the PR's current head as of the last sync, and
// "synced_head_sha": that head (null when the database doesn't hold the PR). The runner fetches live while the sync
// runs every few minutes, so a reader compares the two heads to tell chunks ahead of the sync from chunks behind it.
// 404 when CHUNK_RESULTS_DIR is unset or the PR has no chunks yet.
func (s *Server) handlePRChunks(w http.ResponseWriter, r *http.Request) {
	owner, repo, num := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("number")
	if !chunkNameRe.MatchString(owner) || !chunkNameRe.MatchString(repo) || !chunkNumberRe.MatchString(num) {
		jsonError(w, http.StatusBadRequest, "want /api/prs/OWNER/REPO/NUMBER/chunks")
		return
	}
	if s.chunkResults == "" {
		jsonError(w, http.StatusNotFound, "chunks are not configured")
		return
	}
	number, _ := strconv.Atoi(num)
	doc, err := readChunks(s.chunkResults, owner, repo, number)
	if errors.Is(err, fs.ErrNotExist) {
		jsonError(w, http.StatusNotFound, "no chunks for this PR")
		return
	}
	if err != nil {
		log.Printf("chunks %s/%s#%d: %v", owner, repo, number, err)
		jsonError(w, http.StatusInternalServerError, "stored chunks are unreadable")
		return
	}
	var head string
	if raw, ok := doc["head_sha"]; ok {
		if err := json.Unmarshal(raw, &head); err != nil {
			log.Printf("chunks %s/%s#%d: head_sha: %v", owner, repo, number, err)
			jsonError(w, http.StatusInternalServerError, "stored chunks are unreadable")
			return
		}
	}
	current := ""
	if s.store != nil {
		if current, err = s.store.PRHeadSHA(owner+"/"+repo, number); err != nil {
			log.Printf("chunks %s/%s#%d: %v", owner, repo, number, err)
			jsonError(w, http.StatusInternalServerError, "could not read the PR's current head")
			return
		}
	}
	// Unknown (closed, or not synced yet) is not stale: there is no newer head to compare with.
	stale := current != "" && current != head
	doc["stale"] = json.RawMessage(strconv.FormatBool(stale))
	doc["synced_head_sha"] = json.RawMessage("null")
	if current != "" {
		b, _ := json.Marshal(current)
		doc["synced_head_sha"] = b
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		log.Printf("chunks %s/%s#%d: write: %v", owner, repo, number, err)
	}
}

// readChunks reads RESULTS/OWNER/REPO/N/chunks/latest.json. The caller has validated every segment; the file must
// be a regular file inside the results tree.
func readChunks(dir, owner, repo string, number int) (map[string]json.RawMessage, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("results dir: %w", err)
	}
	p := filepath.Join(root, owner, repo, strconv.Itoa(number), "chunks", "latest.json")
	if !strings.HasPrefix(p, root+string(filepath.Separator)) {
		return nil, fmt.Errorf("path outside the results dir")
	}
	st, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("latest.json is not a regular file")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxChunksFile+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if len(b) > maxChunksFile {
		return nil, fmt.Errorf("latest.json is over %d bytes", maxChunksFile)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("parse: not a JSON object")
	}
	return doc, nil
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
