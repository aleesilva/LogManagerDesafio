package logmanager

type PaymentGateway interface {
	Pay(orderID string, amount float64) (bool, error)
}
