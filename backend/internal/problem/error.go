// Package problem identifies errors whose messages are safe to return to clients.
package problem

// Kind describes the failure without depending on a transport or status code.
type Kind int

const (
	Invalid Kind = iota + 1
	NotFound
	Conflict
	Gone
	Unsupported
	Unprocessable
	Unavailable
)

type Error struct {
	Kind    Kind
	message string
}

func (e *Error) Error() string { return e.message }

func New(kind Kind, message string) error { return &Error{kind, message} }

var (
	ErrMissing = New(NotFound, "Document not found")
	ErrStale   = New(Conflict, "A document has changed. Reopen it and try again.")
)
