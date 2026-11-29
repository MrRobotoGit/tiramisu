package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// mountREST serves the search-and-add tools as REST, on the same job table as /mcp.
func (s *server) mountREST(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/library/resolve-title", restTool(s.resolveTitle, http.StatusOK))
	mux.HandleFunc("POST /api/library/resolve-album", restTool(s.resolveAlbum, http.StatusOK))
	mux.HandleFunc("POST /api/library/search", restTool(s.searchReleases, http.StatusAccepted))
	mux.HandleFunc("POST /api/library/search-album", restTool(s.searchAlbum, http.StatusAccepted))
	mux.HandleFunc("POST /api/library/add-release", restTool(s.addRelease, http.StatusAccepted))
	mux.HandleFunc("POST /api/library/add-album", restTool(s.addAlbum, http.StatusAccepted))
	mux.HandleFunc("POST /api/library/split-pack", restTool(s.splitPack, http.StatusAccepted))
	mux.HandleFunc("GET /api/library/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		res, out, _ := s.getJob(r.Context(), nil, JobInput{JobID: r.PathValue("id"), WaitSeconds: wait})
		if res != nil && res.IsError {
			restError(w, http.StatusNotFound, res)
			return
		}
		restJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /api/library/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, err := s.jobs.Wait(r.Context(), id, 0); err != nil {
			restJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		res, out, _ := s.cancelJob(r.Context(), nil, CancelInput{JobID: id})
		if res != nil && res.IsError {
			restError(w, http.StatusConflict, res)
			return
		}
		restJSON(w, http.StatusOK, out)
	})
}

// restTool decodes the tool's input from the body and answers with its output; a tool error
// (a refused or invalid request, the message says which) is a 400.
func restTool[In, Out any](fn func(context.Context, *sdk.CallToolRequest, In) (*sdk.CallToolResult, Out, error), ok int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in In
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			restJSON(w, http.StatusBadRequest, map[string]string{"error": "the body is not valid JSON: " + err.Error()})
			return
		}
		res, out, err := fn(r.Context(), nil, in)
		switch {
		case err != nil:
			restJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		case res != nil && res.IsError:
			restError(w, http.StatusBadRequest, res)
		default:
			restJSON(w, ok, out)
		}
	}
}

func restError(w http.ResponseWriter, code int, res *sdk.CallToolResult) {
	if c, ok := res.Meta[metaStatus].(int); ok {
		code = c
	}
	msg := "request refused"
	if len(res.Content) > 0 {
		if t, ok := res.Content[0].(*sdk.TextContent); ok {
			msg = t.Text
		}
	}
	restJSON(w, code, map[string]string{"error": msg})
}

func restJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
