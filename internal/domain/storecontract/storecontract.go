// Package storecontract defines the State Store interfaces its consumers use,
// without an implementation.
package storecontract

// TaskStore is the full store surface the daemon needs.
// Consumers depend on TaskStore, never on a concrete type.
type TaskStore interface {
	TaskLifecycle
	TaskParker
	TaskEvents
	TaskQueries
	TaskArchiver
	TaskRetryer
	ReviewGateResponder
	RemediationStarter
}
