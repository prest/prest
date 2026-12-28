package requestbudget

import (
	"context"
	"errors"
)

var ErrExhausted = errors.New("request budget exhausted")

type Charger interface {
	Charge(n int64) error
}

type contextKey struct{}

type noopCharger struct{}

func (noopCharger) Charge(int64) error { return nil }

func With(ctx context.Context, c Charger) context.Context {
	return context.WithValue(ctx, contextKey{}, c)
}

type Reserver interface {
	ReserveAfterBody(n int64)
	ReleaseReserve(keep int64)
}

func Lookup(ctx context.Context) (Charger, bool) {
	if c, ok := ctx.Value(contextKey{}).(Charger); ok && c != nil {
		return c, true
	}
	return nil, false
}

func From(ctx context.Context) Charger {
	if c, ok := Lookup(ctx); ok {
		return c
	}
	return noopCharger{}
}

type Transient interface {
	ChargeTransient(n int64) error
}

func ChargeTransient(c Charger, n int64) error {
	if t, ok := c.(Transient); ok {
		return t.ChargeTransient(n)
	}
	return c.Charge(n)
}

func TransientFunc(c Charger) func(int64) error {
	return func(n int64) error { return ChargeTransient(c, n) }
}

type Stack interface {
	ChargeStack(n int64) error
}

func ChargeStack(c Charger, n int64) error {
	if s, ok := c.(Stack); ok {
		return s.ChargeStack(n)
	}
	return c.Charge(n)
}

func StackFunc(c Charger) func(int64) error {
	return func(n int64) error { return ChargeStack(c, n) }
}
