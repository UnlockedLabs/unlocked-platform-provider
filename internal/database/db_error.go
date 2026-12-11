package database

import (
	"errors"
	"fmt"
	"net/http"

	"gorm.io/gorm"
)

// DBError is a failed query, with the status and message to answer with. A
// status under 500 is the caller's mistake and its message is shown; any
// other is logged and answered generically.
type DBError struct {
	Status      int
	Message     string
	InternalErr error
}

func (e DBError) Error() string {
	return fmt.Sprintf("db error: %s", e.InternalErr.Error())
}

func (e DBError) Unwrap() error { return e.InternalErr }

func NewDBError(err error, msg string) DBError {
	dbErr := DBError{Message: msg, InternalErr: err}
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		dbErr.Status = http.StatusBadRequest
	default:
		dbErr.Status = http.StatusInternalServerError
	}
	return dbErr
}

// internalDBError is a failed query where not finding the row can't happen,
// so even that is logged and answered generically.
func internalDBError(err error, table string) DBError {
	return DBError{Status: http.StatusInternalServerError, Message: fmt.Sprintf("error getting %s", table), InternalErr: err}
}

// refuse is a business rule's refusal from inside a store method, answered
// with msg as a 400 like a handler's own refusals.
func refuse(msg string) DBError {
	return DBError{Status: http.StatusBadRequest, Message: msg, InternalErr: errors.New(msg)}
}

func newGetRecordsDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error getting %s", table))
}

func newCreateDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error creating %s", table))
}

func newUpdateDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error updating %s", table))
}

func newDeleteDBError(err error, table string) DBError {
	return NewDBError(err, fmt.Sprintf("error deleting %s", table))
}
