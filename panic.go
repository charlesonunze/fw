package fw

import (
	"fmt"
	"runtime/debug"
)

// PanicError replaces a panic that fw recovered from application code it
// called, such as a lifecycle hook, runner or health check. fw logs the stack
// when it recovers the panic, then handles the PanicError like an error
// returned by that code. Panics in goroutines that application code starts
// itself cannot be recovered by fw.
type PanicError struct {
	// Value is the value passed to panic.
	Value any
	// Stack is the stack trace of the goroutine that panicked.
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.Value)
}

// Unwrap returns Value when it is an error, so errors.Is and errors.As can
// match the original error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// newPanicError must be called from the deferred function that recovered
// value, so the stack still includes the panicking frames.
func newPanicError(value any) *PanicError {
	return &PanicError{Value: value, Stack: debug.Stack()}
}

// callSafely calls fn and returns a *PanicError if fn panics.
func callSafely(fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = newPanicError(recovered)
		}
	}()
	return fn()
}

// call runs one hook of an application component. A panic is logged with its
// stack and returned as a *PanicError, so callers handle it like any error
// returned by the hook. kind is the log key for the component: module,
// service or transport.
func (a *App) call(kind, name, hook string, fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicErr := newPanicError(recovered)
			a.logger.Error("recovered panic", kind, name, "hook", hook, "error", panicErr, "stack", string(panicErr.Stack))
			err = panicErr
		}
	}()
	return fn()
}
