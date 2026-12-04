package nativeapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/navidrome/navidrome/core"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/server"
)

const maxListeningRoomBody = 4 << 10

type createRoomPayload struct {
	Description string `json:"description"`
	TTLSeconds  int    `json:"ttlSeconds"`
}

func (api *Router) addListeningRoomRoutes(r chi.Router) {
	if api.listeningRooms == nil {
		return
	}
	r.Route("/listeningRoom", func(r chi.Router) {
		r.Post("/", createListeningRoom(api.listeningRooms))
		r.Get("/", listListeningRooms(api.listeningRooms))
		r.With(server.URLParamsMiddleware).Delete("/{id}", revokeListeningRoom(api.listeningRooms))
	})
}

func createListeningRoom(rooms core.ListeningRooms) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var payload createRoomPayload
		if !server.DecodeJSONBody(w, r, maxListeningRoomBody, &payload) {
			return
		}
		if payload.TTLSeconds < 0 {
			http.Error(w, "ttlSeconds must be positive", http.StatusBadRequest)
			return
		}
		room, err := rooms.Create(r.Context(), payload.Description, time.Duration(payload.TTLSeconds)*time.Second)
		if err != nil {
			writeRoomError(w, r, err)
			return
		}
		writeRoomJSON(w, r, room)
	}
}

func listListeningRooms(rooms core.ListeningRooms) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := rooms.List(r.Context())
		if err != nil {
			writeRoomError(w, r, err)
			return
		}
		writeRoomJSON(w, r, list)
	}
}

func revokeListeningRoom(rooms core.ListeningRooms) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		roomID := chi.URLParam(r, "id")
		if err := rooms.Revoke(r.Context(), roomID); err != nil {
			writeRoomError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeRoomJSON(w http.ResponseWriter, r *http.Request, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		log.Error(r.Context(), "Error encoding listening room response", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func writeRoomError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, model.ErrNotFound):
		http.Error(w, "Listening room not found", http.StatusNotFound)
	case errors.Is(err, model.ErrExpired):
		http.Error(w, "Listening room not available anymore", http.StatusGone)
	case errors.Is(err, model.ErrNotAuthorized):
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
	case err != nil:
		log.Error(r.Context(), "Listening room request failed", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}
