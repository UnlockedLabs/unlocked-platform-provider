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
	case errors.Is(err, gorm.ErrForeignKeyViolated),
		errors.Is(err, gorm.ErrDuplicatedKey),
		errors.Is(err, gorm.ErrCheckConstraintViolated):
		dbErr.Status = http.StatusUnprocessableEntity
	default:
		dbErr.Status = http.StatusInternalServerError
	}
	return dbErr
}
