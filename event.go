package logmanager

import "time"

type EventType string

const (
	TypeCreated     EventType = "created"
	TypeReadyToShip EventType = "ready_to_ship"
	TypeShipped     EventType = "shipped"
	TypeDelivered   EventType = "delivered"
	TypeCancelled   EventType = "cancelled"
)

type Payload struct {
	Store string  `json:"store"`
	Value float64 `json:"value"`
}

type Event struct {
	EventID    string    `json:"event_id"`
	OrderID    string    `json:"order_id"`
	Type       EventType `json:"type"`
	OccurredAt time.Time `json:"occurred_at"`
	Payload    Payload   `json:"payload"`
}
