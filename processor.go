package logmanager

type Processor struct {
	gateway PaymentGateway
}

func NewProcessor(gateway PaymentGateway) *Processor {
	return &Processor{gateway: gateway}
}

func (p *Processor) Process(events []Event) []EventResult {
	return nil
}

func (p *Processor) Order(orderID string) (Order, bool) {
	return Order{}, false
}
