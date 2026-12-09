package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

// validationError is a 400 whose message is shown to the user as is.
type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }

func badRequest(msg string) error { return &validationError{msg: msg} }

// writeJSON writes v as JSON with status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// WriteError writes {"error": msg}. Exported for the auth middleware.
func WriteError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeError maps err to a status and a user-facing Korean message.
// Upstream and internal details stay in the server log only.
func writeError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	var ve *validationError
	var ue *upstream.Error
	switch {
	case errors.As(err, &ve):
		WriteError(w, http.StatusBadRequest, ve.msg)
	case errors.As(err, &ue):
		store := "로그 저장소"
		if ue.Upstream == upstream.Prometheus {
			store = "지표 저장소"
		}
		switch ue.Kind {
		case upstream.KindTimeout:
			WriteError(w, http.StatusGatewayTimeout, store+"가 제때 응답하지 않았어요. 구간을 줄여서 다시 시도해 주세요.")
		case upstream.KindUnauthorized:
			WriteError(w, http.StatusBadGateway, store+" 권한이 없어요. 관리자에게 문의해 주세요.")
		case upstream.KindCanceled:
			// The client went away; nobody reads this response.
			WriteError(w, http.StatusBadGateway, "요청이 취소됐어요.")
		default:
			WriteError(w, http.StatusBadGateway, store+"에서 데이터를 가져오지 못했어요.")
		}
	default:
		logger.ErrorContext(r.Context(), "internal server error", slog.String("error", err.Error()))
		WriteError(w, http.StatusInternalServerError, "서버에서 오류가 발생했어요.")
	}
}
