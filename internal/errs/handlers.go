package errs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"

	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/mtariq99/retrievion/internal/response"
)

// HTTPStatus converts an application error into an HTTP status code.
func HTTPStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var validationErrors validator.ValidationErrors
	if errors.As(err, &validationErrors) {
		return http.StatusBadRequest
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return http.StatusBadRequest
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return http.StatusBadRequest
	}

	if errors.Is(err, io.EOF) {
		return http.StatusBadRequest
	}

	switch {
	// ---------------------------------------------------------------------
	// 400 Bad Request
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrInvalidRequest),
		errors.Is(err, ErrValidation),
		errors.Is(err, ErrMissingRequiredFields),
		errors.Is(err, ErrInvalidReference),

		// IDs
		errors.Is(err, ErrInvalidID),
		errors.Is(err, ErrMissingID),
		errors.Is(err, ErrIDRequired),
		errors.Is(err, ErrMissingUserID),
		errors.Is(err, ErrMissingDocumentID),
		errors.Is(err, ErrInvalidTenantID),
		errors.Is(err, ErrTenantIDRequired),

		// User / auth input
		errors.Is(err, ErrMissingName),
		errors.Is(err, ErrMissingUserName),
		errors.Is(err, ErrMissingPhone),
		errors.Is(err, ErrMissingEmail),
		errors.Is(err, ErrInvalidEmail),
		errors.Is(err, ErrMissingPassword),
		errors.Is(err, ErrInvalidPassword),
		errors.Is(err, ErrPasswordMismatch),
		errors.Is(err, ErrMissingProvider),
		errors.Is(err, ErrMissingOTP),

		// Pagination, files, queries
		errors.Is(err, ErrInvalidPage),
		errors.Is(err, ErrInvalidPageSize),
		errors.Is(err, ErrInvalidFileExtension),
		errors.Is(err, ErrInvalidFileSize),
		errors.Is(err, ErrUnsupportedFileType),
		errors.Is(err, ErrDocumentTooLarge),
		errors.Is(err, ErrMissingQuery),
		errors.Is(err, ErrInvalidQuery),
		errors.Is(err, ErrEmptyInput),

		// Chat / invitations
		errors.Is(err, ErrMissingConversationID),
		errors.Is(err, ErrMissingMessage),
		errors.Is(err, ErrInvalidMessage),
		errors.Is(err, ErrInvalidTitle),
		errors.Is(err, ErrInvalidInvitation),
		errors.Is(err, ErrInvalidInvitationToken),

		// Uploads
		errors.Is(err, ErrEmptyFile),
		errors.Is(err, ErrInvalidFilename),
		errors.Is(err, ErrMissingDocument),

		// Sources
		errors.Is(err, ErrMissingSourceID),
		errors.Is(err, ErrMissingSyncRunID),
		errors.Is(err, ErrSourceValidation),
		errors.Is(err, ErrInvalidURL):

		return http.StatusBadRequest

	// ---------------------------------------------------------------------
	// 401 Unauthorized
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrUnauthorized),
		errors.Is(err, ErrInvalidCredentials),
		errors.Is(err, ErrInvalidToken),
		errors.Is(err, ErrInvalidSelectionToken),
		errors.Is(err, ErrEmailNotVerified),
		errors.Is(err, ErrCurrentPasswordIncorrect),
		errors.Is(err, ErrRefreshReuseDetected):

		return http.StatusUnauthorized

	// ---------------------------------------------------------------------
	// 403 Forbidden
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrForbidden),
		errors.Is(err, ErrAccountDisabled),
		errors.Is(err, ErrAccountLocked),
		errors.Is(err, ErrNoTenantMembership),
		errors.Is(err, ErrSourceForbidden),
		errors.Is(err, ErrBlockedAddress),
		errors.Is(err, ErrTenantAccessDenied):

		return http.StatusForbidden

	// ---------------------------------------------------------------------
	// 404 Not Found
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrNotFound),
		errors.Is(err, ErrSourceNotFound),
		errors.Is(err, ErrInvitationNotFound):

		return http.StatusNotFound

	// ---------------------------------------------------------------------
	// 408 Request Timeout
	// ---------------------------------------------------------------------
	case errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled):
		return http.StatusRequestTimeout

	// ---------------------------------------------------------------------
	// 409 Conflict
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrAlreadyExists),
		errors.Is(err, ErrConflict),
		errors.Is(err, ErrInvitationAlreadyPending),
		errors.Is(err, ErrDocumentProcessing),
		errors.Is(err, ErrSourceDuplicate),
		errors.Is(err, ErrDocumentAlreadyProcessed),
		errors.Is(err, ErrDuplicateDocument):

		return http.StatusConflict
	// ---------------------------------------------------------------------
	// 413 Payload Too Large
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrTooLarge),
		errors.Is(err, ErrFileTooLarge):
		return http.StatusRequestEntityTooLarge

	// ---------------------------------------------------------------------
	// 422 Unprocessable Entity
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrDocumentEmpty),
		errors.Is(err, ErrDocumentInaccessible),
		errors.Is(err, ErrNotHTML),
		errors.Is(err, ErrNoContent),
		errors.Is(err, ErrDocumentCorrupt),
		errors.Is(err, ErrChunkingFailed):

		return http.StatusUnprocessableEntity

	// ---------------------------------------------------------------------
	// 429 Too Many Requests
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrLLMRateLimited),
		errors.Is(err, ErrEmbeddingRateLimited):

		return http.StatusTooManyRequests

	// ---------------------------------------------------------------------
	// 502 Bad Gateway (upstream provider failures)
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrLLMGenerationFailed),
		errors.Is(err, ErrLLMAuthentication),
		errors.Is(err, ErrLLMInvalidRequest),
		errors.Is(err, ErrEmbeddingFailed),
		errors.Is(err, ErrEmbeddingAuthentication),
		errors.Is(err, ErrEmbeddingInvalidRequest),
		errors.Is(err, ErrDimensionMismatch),
		errors.Is(err, ErrRetrievalFailed),
		errors.Is(err, ErrIndexingFailed),
		errors.Is(err, ErrUpstreamStatus),
		errors.Is(err, ErrVectorSearchFailed):

		return http.StatusBadGateway

		// ---------------------------------------------------------------------
		// 503 Service Unavailable
		// ---------------------------------------------------------------------
	case errors.Is(err, ErrDatabaseUnavailable),
		errors.Is(err, ErrRedisUnavailable),
		errors.Is(err, ErrLLMUnavailable),
		errors.Is(err, ErrEmbeddingUnavailable),
		errors.Is(err, ErrVectorStoreUnavailable),
		errors.Is(err, ErrRetryable):

		return http.StatusServiceUnavailable

	// ---------------------------------------------------------------------
	// 504 Gateway Timeout
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrDatabaseTimeout),
		errors.Is(err, ErrLLMTimeout):

		return http.StatusGatewayTimeout

	// ---------------------------------------------------------------------
	// 500 Internal Server Error (explicit, so they're intentional)
	// ---------------------------------------------------------------------
	case errors.Is(err, ErrInternal),
		errors.Is(err, ErrTransactionFailed),
		errors.Is(err, ErrGenerateToken):

		return http.StatusInternalServerError

	default:
		return http.StatusInternalServerError
	}
}

// HandlerError converts an application error into a safe HTTP response.
//
// Important:
//   - 4xx errors may expose their safe application-level message.
//   - 5xx errors are logged internally and replaced with ErrInternal.
//   - Raw infrastructure/database/provider errors must never be exposed
//     directly to clients.
func HandlerError(c *gin.Context, err error) {
	if err == nil {
		return
	}

	status := HTTPStatus(err)

	if status >= http.StatusInternalServerError {
		if hub := sentrygin.GetHubFromContext(c); hub != nil {
			hub.CaptureException(err)
		}

		log.Printf("internal error: %+v", err)

		response.WriteErrorResponse(c, ErrInternal.Error(), status)
		return
	}

	response.WriteErrorResponse(c, err.Error(), status)
}
