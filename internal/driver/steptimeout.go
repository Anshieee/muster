package driver

import (
	"fmt"
	"time"
)

// StepTimeout is a driver step that ran out of time (muster #476).
//
// A deadline used to reach the service as a bare context error, and the service
// could only say one thing about it: "no answer within <the caller's deadline>".
// That is wrong whenever the step was bounded by a budget of its own that is
// shorter than the caller's: a 10 s readiness wait that ends a create at 10 s
// was reported as "no answer within 30s", sending the operator to look for a
// 30 s problem. A step that has a budget of its own, or that wants its name on
// the message, returns this instead; it wraps the context error, so every
// errors.Is(err, context.DeadlineExceeded) already in the code keeps answering.
type StepTimeout struct {
	// Step names what was being done, as a noun phrase that reads in the middle
	// of a sentence ("the wait for the runtime to become ready").
	Step string
	// Budget is the step's own budget, when that is what ran out. Zero means the
	// step's own budget was not the limit: the request's deadline ran out (or the
	// caller went away) while the step was running.
	Budget time.Duration
	// Err is the context error that ended the step.
	Err error
	// Hint is an optional fixed sentence a driver adds to say what to look at
	// when the step ran out of time — a condition of the session's own project,
	// say, that the caller cannot see from the step's name alone (muster #722).
	// It is the driver's own words, never the wrapped error's text, and empty
	// (the ordinary case) for a step with nothing more to say.
	Hint string
}

// Error reads on its own, because a layer that folds the error into a longer
// sentence (the park reason, a log line) has nothing else to say it with.
func (e *StepTimeout) Error() string {
	msg := e.Step + " was cut short"
	if e.Budget > 0 {
		msg = fmt.Sprintf("%s ran past its own budget of %s", e.Step, e.Budget)
	} else if e.Err != nil {
		msg = fmt.Sprintf("%s was cut short: %v", e.Step, e.Err)
	}
	if e.Hint != "" {
		msg += "; " + e.Hint
	}
	return msg
}

// Unwrap returns the context error, so errors.Is(err, context.DeadlineExceeded)
// and errors.Is(err, context.Canceled) see through a StepTimeout.
func (e *StepTimeout) Unwrap() error { return e.Err }
