package server

import (
	"errors"
	"io"
	"net/http"

	"t10-collab/internal/codehost"
	"t10-collab/internal/policy"
)

// codeDeliveryRoute takes a code host's deliveries: no bearer token, the
// hook's signature instead. Workbench passes them on from its public door.
const codeDeliveryRoute = codehost.PathPrefix + "{hook}"

// maxDelivery is the largest delivery taken, GitHub's own cap.
const maxDelivery = 5 << 20

func (s *Server) handleListCodeHooks(w http.ResponseWriter, r *http.Request, c policy.Caller) {
	hooks, err := s.CodeHooks.List(r.Context(), c, r.PathValue("id"))
	if err != nil {
		failure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hooks": hooks})
}

func (s *Server) handleAddCodeHook(w http.ResponseWriter, r *http.Request, c policy.Caller) {
	var req struct {
		Provider string `json:"provider"`
		Name     string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	hook, err := s.CodeHooks.Add(r.Context(), c, r.PathValue("id"), req.Provider, req.Name)
	if err != nil {
		failure(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, hook)
}

func (s *Server) handleRemoveCodeHook(w http.ResponseWriter, r *http.Request, c policy.Caller) {
	if err := s.CodeHooks.Remove(r.Context(), c, r.PathValue("id"), r.PathValue("hook")); err != nil {
		failure(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleCodeDelivery takes one delivery. The size is checked first, then the
// hook and the signature, before anything is read from the body. Neither the
// body nor the signature is logged.
func (s *Server) handleCodeDelivery(w http.ResponseWriter, r *http.Request) {
	if !s.CodeHooks.Enabled() {
		failure(w, r, codehost.ErrNoKey)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDelivery))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "a delivery is at most 5 MB")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body couldn't be read")
		return
	}
	res, err := s.CodeHooks.Deliver(r.Context(), r.PathValue("hook"), r.Header.Get("X-GitHub-Event"),
		r.Header.Get("X-GitHub-Delivery"), r.Header.Get("X-Hub-Signature-256"), body)
	if err != nil {
		failure(w, r, err)
		return
	}
	writeJSON(w, res.Status, res)
}
