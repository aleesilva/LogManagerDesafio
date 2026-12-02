package logmanager

// PaymentGateway é a borda externa do enunciado: Pay(orderID, amount)
// devolve ok ou erro. Retry, chave de idempotência e DLQ ficam no
// BillingService. Se o retry morasse aqui, o gateway não saberia que
// este userID+orderID já foi aceito — um replay de webhook ou uma
// segunda run da fila cobraria o motorista outra vez.
type PaymentGateway interface {
	// Pay cobra. true e err == nil = dinheiro aceito. false ou erro =
	// falha; quem decide tentar de novo ou guardar o pagamento é o
	// BillingService, não esta interface.
	Pay(orderID string, amount float64) (bool, error)
}
