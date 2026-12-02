package logmanager

type OrderStatus string

const (
	StatusCreated     OrderStatus = "created"
	StatusReadyToShip OrderStatus = "ready_to_ship"
	StatusShipped     OrderStatus = "shipped"
	StatusDelivered   OrderStatus = "delivered"
	StatusCancelled   OrderStatus = "cancelled"
)

type Order struct {
	ID     string
	Status OrderStatus
	Store  string
	Value  float64
}
