package multidb

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Typed errors so callers can map them to HTTP status codes.
var (
	ErrUnknownField    = errors.New("multidb: unknown field")
	ErrUnknownOperator = errors.New("multidb: unknown operator")
	ErrTypeMismatch    = errors.New("multidb: type mismatch")
	ErrLimitExceeded   = errors.New("multidb: limit exceeded")
	ErrQuota           = errors.New("multidb: quota exceeded")
	ErrNotFound        = errors.New("multidb: not found")
	ErrBadSpec         = errors.New("multidb: bad spec")
	ErrConflict        = errors.New("multidb: conflict")  // duplicate name
	ErrForbidden       = errors.New("multidb: forbidden") // no tenant, or RLS refused the write
	ErrNotInstalled    = errors.New("multidb: schema not installed; call Ensure")

	// ErrIndexRebuild means that UpdateField changed the field, but the field has lost its index.
	// It comes together with the cause, so check for it before the errors above.
	ErrIndexRebuild = errors.New("multidb: index rebuild failed")
)

// Error is a refused call: a typed sentinel, a message for people and fields for programs.
// The message may change between releases; the fields are listed in docs/spec.md.
type Error struct {
	Kind    error  // one of the sentinels above
	Message string // e.g. "unknown field price"

	Code   string // SQLSTATE, e.g. "MD004"
	Detail ErrorDetail
}

// ErrorDetail says what an Error is about. What does not apply or is not known is zero.
type ErrorDetail struct {
	// Resource is what ran out (ErrLimitExceeded, ErrQuota) or was not found (ErrNotFound).
	// For the first two Max is the limit. Used is what this call needed for a limit on one
	// call, and what was in use before it for a limit on a stock: records, bytes, indexes.
	Resource string `json:"resource,omitempty"`
	Max      int64  `json:"max,omitempty"`
	Used     int64  `json:"used,omitempty"`

	Field string `json:"field,omitempty"` // the field concerned, if it is about one
}

func (e *Error) Error() string { return fmt.Sprintf("%v: %s", e.Kind, e.Message) }
func (e *Error) Unwrap() error { return e.Kind }

var sqlstateKinds = map[string]error{
	"MD001": ErrUnknownField,
	"MD002": ErrUnknownOperator,
	"MD003": ErrTypeMismatch,
	"MD004": ErrLimitExceeded,
	"MD005": ErrQuota,
	"MD006": ErrNotFound,
	"MD007": ErrBadSpec,
}

func notFound(resource string) *Error {
	return &Error{Kind: ErrNotFound, Code: "MD006", Message: resource + " not found", Detail: ErrorDetail{Resource: resource}}
}

func badSpec(message string) *Error {
	return &Error{Kind: ErrBadSpec, Code: "MD007", Message: message}
}

// wrap converts the SQLSTATEs a caller can cause into typed errors; everything else passes
// through.
func wrap(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	e := &Error{Code: pgErr.Code}
	if kind, ok := sqlstateKinds[pgErr.Code]; ok {
		e.Kind, e.Message = kind, pgErr.Message
		var d ErrorDetail
		if json.Unmarshal([]byte(pgErr.Detail), &d) == nil {
			e.Detail = d
		}
		return e
	}
	switch pgErr.Code {
	case "57014": // query_canceled: statement_timeout
		e.Kind, e.Message, e.Detail.Resource = ErrLimitExceeded, "statement timeout", "statement_timeout"
	case "54000": // program_limit_exceeded: a value larger than an index entry can be
		e.Kind, e.Message, e.Detail.Resource = ErrLimitExceeded, "value too long for an indexed field", "indexed_value"
	case "54001", "54011", "54023": // too deeply nested, too many columns or arguments
		e.Kind, e.Message = ErrBadSpec, "too complex"
	case "23505": // unique_violation: a name already taken within its parent
		e.Kind, e.Message = ErrConflict, "duplicate name"
	case "23503": // foreign_key_violation: the parent is missing or belongs to another tenant
		e.Kind, e.Message = ErrNotFound, "parent not found"
	case "23514": // check_violation: invalid name, type or reserved name
		e.Kind, e.Message = ErrBadSpec, "invalid value: "+pgErr.ConstraintName
	case "42501": // insufficient_privilege: RLS refused the row
		e.Kind, e.Message = ErrForbidden, "not permitted for this tenant"
	default:
		if !strings.HasPrefix(pgErr.Code, "22") { // data_exception
			return err
		}
		// Postgres' message quotes the value, which may not be the caller's to see or log.
		e.Kind, e.Message = ErrTypeMismatch, "a value does not fit its type"
	}
	return e
}
