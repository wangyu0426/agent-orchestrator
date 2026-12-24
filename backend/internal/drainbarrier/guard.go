package drainbarrier

import "context"

// Guard is the production admission point. Every admission source asks it for
// a section before it creates, retries or transfers work, and ends the section
// when the work it started has settled. A held admission commits nothing.
type Guard interface {
	// Admit refuses with ErrHeld while a barrier holds scope. Otherwise it
	// registers the work as in flight until release is called, so an
	// inventory sees it. Release is never nil on success and is idempotent.
	Admit(ctx context.Context, scope string, source Source) (release func(), err error)
}

type sourceKey struct{}

// WithSource records which admission source a call belongs to, so a shared
// entry point such as session spawn attributes the admission to its caller.
func WithSource(ctx context.Context, s Source) context.Context {
	return context.WithValue(ctx, sourceKey{}, s)
}

// SourceFrom returns the source recorded by WithSource, or def.
func SourceFrom(ctx context.Context, def Source) Source {
	if s, ok := ctx.Value(sourceKey{}).(Source); ok && s.Valid() {
		return s
	}
	return def
}

// Admit asks g, treating a nil guard as an unwired install that admits.
func Admit(ctx context.Context, g Guard, scope string, source Source) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	return g.Admit(ctx, scope, source)
}
