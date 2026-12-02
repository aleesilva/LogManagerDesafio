package logmanager

type Outcome string

const (
	OutcomeApplied Outcome = "applied"
	OutcomeIgnored Outcome = "ignored"
	OutcomeError   Outcome = "error"
)

type EventResult struct {
	EventID string
	OrderID string
	Outcome Outcome
	Reason  string
}

type EventResults []EventResult
