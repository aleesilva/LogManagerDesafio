package logmanager

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func loadSampleEvents(t *testing.T) []Event {
	t.Helper()
	raw, err := os.ReadFile("testdata/events.json")
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("sample events empty")
	}
	return events
}

type payment struct {
	orderID string
	amount  float64
}

// Fails the first Pay call per order, succeeds from the second on (txt fixture).
type flakyGateway struct {
	calls    map[string]int
	payments []payment
}

func newFlakyGateway() *flakyGateway {
	return &flakyGateway{calls: map[string]int{}}
}

func (g *flakyGateway) Pay(orderID string, amount float64) (bool, error) {
	g.calls[orderID]++
	if g.calls[orderID] == 1 {
		return false, errors.New("gateway timeout")
	}
	g.payments = append(g.payments, payment{orderID: orderID, amount: amount})
	return true, nil
}

func (g *flakyGateway) amountsFor(orderID string) []float64 {
	var out []float64
	for _, p := range g.payments {
		if p.orderID == orderID {
			out = append(out, p.amount)
		}
	}
	return out
}

func processSample(t *testing.T) (*Processor, *flakyGateway, []Event, []EventResult) {
	t.Helper()
	events := loadSampleEvents(t)
	gw := newFlakyGateway()
	p := NewProcessor(gw)
	return p, gw, events, p.Process(events)
}

func resultsFor(results []EventResult, eventID string) []EventResult {
	var out []EventResult
	for _, r := range results {
		if r.EventID == eventID {
			out = append(out, r)
		}
	}
	return out
}

func TestProcess_PED100_statusDeliveredAndPaysFifteenOnce(t *testing.T) {
	p, gw, _, _ := processSample(t)

	order, ok := p.Order("PED-100")
	if !ok {
		t.Fatal("PED-100 missing")
	}
	if order.Status != StatusDelivered {
		t.Fatalf("PED-100 status=%q want delivered", order.Status)
	}

	got := gw.amountsFor("PED-100")
	if len(got) != 1 || got[0] != 15.00 {
		t.Fatalf("PED-100 payments=%v want [15.00] once", got)
	}
}

func TestProcess_PED200_statusCancelledAndNoPayment(t *testing.T) {
	p, gw, _, _ := processSample(t)

	order, ok := p.Order("PED-200")
	if !ok {
		t.Fatal("PED-200 missing")
	}
	if order.Status != StatusCancelled {
		t.Fatalf("PED-200 status=%q want cancelled", order.Status)
	}

	got := gw.amountsFor("PED-200")
	if len(got) != 0 {
		t.Fatalf("PED-200 payments=%v want none", got)
	}
}

func TestProcess_PED300_deliveredBeforeCreatedStillPaysTwentyOnce(t *testing.T) {
	p, gw, _, _ := processSample(t)

	order, ok := p.Order("PED-300")
	if !ok {
		t.Fatal("PED-300 missing")
	}
	if order.Status != StatusDelivered {
		t.Fatalf("PED-300 status=%q want delivered", order.Status)
	}

	got := gw.amountsFor("PED-300")
	if len(got) != 1 || got[0] != 20.00 {
		t.Fatalf("PED-300 payments=%v want [20.00] once", got)
	}
}

func TestProcess_duplicateEventIDIgnored(t *testing.T) {
	_, _, _, results := processSample(t)

	dup := resultsFor(results, "evt-004")
	if len(dup) != 2 {
		t.Fatalf("evt-004 results=%d want 2 (one per input occurrence)", len(dup))
	}

	var applied, ignored int
	for _, r := range dup {
		switch r.Outcome {
		case OutcomeApplied:
			applied++
		case OutcomeIgnored:
			ignored++
			if r.Reason == "" {
				t.Fatal("ignored duplicate evt-004 missing reason")
			}
		}
	}
	if applied != 1 || ignored != 1 {
		t.Fatalf("evt-004 applied=%d ignored=%d want 1 and 1", applied, ignored)
	}
}

func TestProcess_outOfOrderShippedAfterDeliveredStillDelivered(t *testing.T) {
	p, _, events, _ := processSample(t)

	if events[2].EventID != "evt-004" || events[2].Type != TypeDelivered {
		t.Fatalf("fixture drift: events[2]=%s %s", events[2].EventID, events[2].Type)
	}
	if events[3].EventID != "evt-003" || events[3].Type != TypeShipped {
		t.Fatalf("fixture drift: events[3]=%s %s", events[3].EventID, events[3].Type)
	}

	order, ok := p.Order("PED-100")
	if !ok {
		t.Fatal("PED-100 missing")
	}
	if order.Status != StatusDelivered {
		t.Fatalf("out-of-order PED-100 status=%q want delivered", order.Status)
	}
}

func TestProcess_shippedAfterCancelledIgnored(t *testing.T) {
	_, _, _, results := processSample(t)

	got := resultsFor(results, "evt-012")
	if len(got) != 1 {
		t.Fatalf("evt-012 results=%d want 1", len(got))
	}
	if got[0].Outcome != OutcomeIgnored {
		t.Fatalf("evt-012 outcome=%q want ignored (shipped after cancelled)", got[0].Outcome)
	}
	if got[0].Reason == "" {
		t.Fatal("evt-012 ignored missing reason")
	}
}

func TestProcess_gatewayFirstFailureDoesNotLosePayment(t *testing.T) {
	_, gw, _, _ := processSample(t)

	if gw.calls["PED-100"] < 2 {
		t.Fatalf("PED-100 gateway calls=%d want retry after first failure", gw.calls["PED-100"])
	}
	if gw.calls["PED-300"] < 2 {
		t.Fatalf("PED-300 gateway calls=%d want retry after first failure", gw.calls["PED-300"])
	}

	if got := gw.amountsFor("PED-100"); len(got) != 1 || got[0] != 15.00 {
		t.Fatalf("PED-100 lost payment after gateway failure: %v", got)
	}
	if got := gw.amountsFor("PED-300"); len(got) != 1 || got[0] != 20.00 {
		t.Fatalf("PED-300 lost payment after gateway failure: %v", got)
	}
}

func TestProcess_replayDoesNotPayTwice(t *testing.T) {
	events := loadSampleEvents(t)
	gw := newFlakyGateway()
	p := NewProcessor(gw)

	p.Process(events)
	p.Process(events)

	if n := len(gw.amountsFor("PED-100")); n != 1 {
		t.Fatalf("PED-100 paid %d times, want 1 (replay)", n)
	}
	if n := len(gw.amountsFor("PED-300")); n != 1 {
		t.Fatalf("PED-300 paid %d times, want 1 (replay)", n)
	}
	if n := len(gw.amountsFor("PED-200")); n != 0 {
		t.Fatalf("PED-200 paid %d times, want 0", n)
	}
}

func TestProcess_oneResultPerInputEventWithClearOutcome(t *testing.T) {
	_, _, events, results := processSample(t)

	if len(results) != len(events) {
		t.Fatalf("results=%d want %d (one per input event)", len(results), len(events))
	}

	for i, r := range results {
		if r.EventID != events[i].EventID {
			t.Errorf("result[%d].EventID=%q want %q", i, r.EventID, events[i].EventID)
		}
		if r.OrderID != events[i].OrderID {
			t.Errorf("result[%d].OrderID=%q want %q", i, r.OrderID, events[i].OrderID)
		}
		switch r.Outcome {
		case OutcomeApplied, OutcomeIgnored, OutcomeError:
		default:
			t.Errorf("result[%d] %s invalid outcome %q", i, r.EventID, r.Outcome)
		}
		if r.Outcome != OutcomeApplied && r.Reason == "" {
			t.Errorf("result[%d] %s outcome %s missing reason", i, r.EventID, r.Outcome)
		}
	}
}
