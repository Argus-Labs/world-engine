package ecs

import "github.com/rotisserie/eris"

var (
	// ErrEntityNotFound is returned when attempting to operate on a non-existent or destroyed entity.
	ErrEntityNotFound = eris.New("entity does not exist")

	// ErrComponentNotFound is returned when looking up a component type that is not registered.
	ErrComponentNotFound = eris.New("component is not registered")

	// ErrComponentNotPresent is returned when a live entity does not have the requested component.
	ErrComponentNotPresent = eris.New("entity does not have component")

	// ErrSystemEventNotFound is returned when looking up a system event type that is not registered.
	ErrSystemEventNotFound = eris.New("system event is not registered")

	// ErrSingleNoResult is returned by Single when zero entities match.
	ErrSingleNoResult = eris.New("expected exactly 1 result, got 0")

	// ErrSingleMultipleResult is returned by Single when more than one entity matches.
	ErrSingleMultipleResult = eris.New("expected exactly 1 result, got more than 1")
)
