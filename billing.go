// Cobrança do motorista quando o PaymentGateway falha.
//
// O pedido junta três regras:
//
//  1. Retry de 3 a 5 vezes, com o teto vindo de config.
//  2. Não perder pagamento. A chave de idempotência é userID+orderID
//     (o enunciado escreve userId concatenado com orderId) e, se o
//     gateway continuar falhando, o pagamento cai numa dead-letter
//     queue com o aviso "Falha. Entre em contato".
//  3. O pagamento ocorre a cada 15 dias. Se no dia 16 a cobrança
//     falhar por qualquer motivo, o status devolvido é "processamento":
//     não foi pago e também não foi descartado.
//
// A DLQ é fila simulada: um slice neste processo, sem broker. Ela só
// trabalha às 6h, 8h, 10h, 12h e 14h. Cada execução grava o status
// daquela run. Na quinta run ainda com falha sai um alerta só — SMS,
// e-mail, ou o time financeiro.
//
// Existem dois "quinta tentativa", e eles não se misturam:
//
//   - Attempts conta o retry imediato dentro de Charge. O teto é
//     MaxAttempts (3, 4 ou 5). Esgotou esse teto, o pagamento entra
//     na DLQ. Com config 5, a 5ª falha imediata enfileira; com config
//     3, enfileira na 3ª. O número é a config porque o pedido pediu
//     o intervalo parametrizável, não um 5 cravado no retry rápido.
//   - DLQAttempts conta uma tentativa por run da fila. A grade tem
//     cinco horários, então a 5ª run com falha dispara o alerta.
//     Esse 5 é o tamanho da grade, não o MaxAttempts.
package logmanager

import (
	"fmt"
	"time"
)

const (
	// Processamento: o dia 16 falhou. O pagamento segue vivo, no retry
	// ou já dentro da DLQ, até alguém conseguir cobrar ou até o alerta.
	PaymentStatusProcessamento = "processamento"
	// Pago: o gateway aceitou. A chave impede uma segunda cobrança.
	PaymentStatusPago = "pago"

	// Ignorada: RunDLQ foi chamado fora de 6/8/10/12/14. A run existe
	// no histórico, mas não mexe no gateway. Sem isso, um cron a cada
	// hora cobraria de novo e furaria a grade pedida.
	DLQStatusIgnorada = "ignorada"
	// Concluida: a run rodou na grade. O status é da execução da fila,
	// não do pagamento. Pagamento ainda em falha deixa a run concluída
	// e o item continua na DLQ.
	DLQStatusConcluida = "concluida"

	// Um alerta, um canal. Telefone ganha do e-mail; os dois ganham
	// do financeiro. O pedido diz "e-mail ou SMS" para o usuário, ou
	// o alerta do financeiro quando não há para quem chamar.
	AlertEmail      = "email"
	AlertSMS        = "sms"
	AlertFinanceiro = "financeiro"
)

// PaymentConfig é o teto do retry imediato. Fora de 3..5 o serviço
// nem sobe: o pedido limitou a faixa, então 2 ou 6 seria outra regra.
type PaymentConfig struct {
	MaxAttempts int
}

// ChargeRequest é uma cobrança de ciclo. CycleStart é o dia 1.
// Email e Phone só entram na hora do alerta; não vão para o gateway.
type ChargeRequest struct {
	UserID     string
	OrderID    string
	Amount     float64
	CycleStart time.Time
	Email      string
	Phone      string
}

// PaymentState é o que o chamador enxerga. Attempts é o retry rápido.
// DLQAttempts é quantas runs da fila já falharam neste pagamento.
type PaymentState struct {
	IdempotencyKey string
	Status         string
	Attempts       int
	DLQAttempts    int
}

// DLQRunState é o status de UMA execução da fila. Hour guarda o
// relógio que foi pedido (inclusive quando a run é ignorada), para
// o histórico mostrar por que aquela passagem não cobrou.
type DLQRunState struct {
	Hour   int
	Status string
}

// ContactAlert é o "entre em contato" depois que a DLQ esgota.
// Simulado: fica numa lista, não dispara SMTP nem SMS de verdade.
type ContactAlert struct {
	Channel string
	To      string
	Message string
}

// paymentRecord é o pagamento guardado. orderID e amount ficam aqui
// porque a DLQ precisa chamar Pay de novo sem o ChargeRequest original.
// alerted trava o segundo aviso: a 6ª run não manda outro e-mail.
type paymentRecord struct {
	state   PaymentState
	orderID string
	amount  float64
	email   string
	phone   string
	inDLQ   bool
	alerted bool
}

// BillingService segura gateway, relógio e a fila simulada.
// byKey é o índice da idempotência. queue é a DLQ, em ordem de entrada.
// now é injetado para o teste cravar o dia 16 sem esperar o calendário.
type BillingService struct {
	gw     PaymentGateway
	max    int
	now    func() time.Time
	byKey  map[string]*paymentRecord
	queue  []string
	runs   []DLQRunState
	alerts []ContactAlert
}

func NewBillingService(gw PaymentGateway, cfg PaymentConfig, now func() time.Time) (*BillingService, error) {
	if cfg.MaxAttempts < 3 || cfg.MaxAttempts > 5 {
		return nil, fmt.Errorf("MaxAttempts %d fora do intervalo 3..5", cfg.MaxAttempts)
	}
	if gw == nil {
		return nil, fmt.Errorf("gateway obrigatorio")
	}
	if now == nil {
		now = time.Now
	}
	return &BillingService{
		gw:    gw,
		max:   cfg.MaxAttempts,
		now:   now,
		byKey: map[string]*paymentRecord{},
	}, nil
}

// Charge cobra uma vez por chave. Replay do mesmo userID+orderID
// devolve o estado já decidido e não chama o gateway de novo — é o
// "nunca paga o mesmo pedido duas vezes" aplicado à falha também.
//
// No dia de cobrança o status nasce processamento. Cada falha do
// gateway consome uma tentativa, até MaxAttempts. Sucesso vira pago
// e não entra na fila. Esgotou o teto: continua processamento e vai
// para a DLQ. O dinheiro não some no erro.
func (s *BillingService) Charge(req ChargeRequest) (PaymentState, error) {
	if req.UserID == "" || req.OrderID == "" {
		return PaymentState{}, fmt.Errorf("user e pedido obrigatorios")
	}
	// Concatenação crua, como no enunciado: $userId . $orderId.
	// Sem separador, para a chave do teste e a do brief serem a mesma.
	key := req.UserID + req.OrderID
	if rec, ok := s.byKey[key]; ok {
		return rec.state, nil
	}
	// Fora do dia 16 (e dos dias 31, 46, …) não há cobrança. Cobrar
	// no meio do ciclo inventaria um pagamento que o pedido não pediu.
	if !isChargeDay(req.CycleStart, s.now()) {
		return PaymentState{}, fmt.Errorf("cobranca fora do dia de pagamento")
	}

	// Grava antes do loop. A chave passa a existir no meio das
	// tentativas: um segundo Charge concorrente neste processo acha
	// o registro e não abre outra cobrança.
	rec := &paymentRecord{
		state: PaymentState{
			IdempotencyKey: key,
			Status:         PaymentStatusProcessamento,
		},
		orderID: req.OrderID,
		amount:  req.Amount,
		email:   req.Email,
		phone:   req.Phone,
	}
	s.byKey[key] = rec

	for attempt := 1; attempt <= s.max; attempt++ {
		rec.state.Attempts = attempt
		ok, err := s.gw.Pay(req.OrderID, req.Amount)
		// false sem erro também é falha: o gateway recusou. Só true
		// com err == nil conta como dinheiro aceito.
		if err == nil && ok {
			rec.state.Status = PaymentStatusPago
			return rec.state, nil
		}
	}

	rec.inDLQ = true
	s.queue = append(s.queue, key)
	return rec.state, nil
}

// DLQ devolve quem ainda está na fila. Pago sai daqui; processamento
// esgotado no retry fica, mesmo depois do alerta, porque o pagamento
// não foi concluído — só escalado.
func (s *BillingService) DLQ() []PaymentState {
	out := make([]PaymentState, 0, len(s.queue))
	for _, key := range s.queue {
		rec := s.byKey[key]
		if rec == nil || !rec.inDLQ {
			continue
		}
		out = append(out, rec.state)
	}
	return out
}

// Runs é o histórico de cada passagem da fila, inclusive as ignoradas.
// A cópia evita que o chamador apague o rastro da run.
func (s *BillingService) Runs() []DLQRunState {
	out := make([]DLQRunState, len(s.runs))
	copy(out, s.runs)
	return out
}

// Alerts é a caixa de saída simulada (e-mail, SMS ou financeiro).
func (s *BillingService) Alerts() []ContactAlert {
	out := make([]ContactAlert, len(s.alerts))
	copy(out, s.alerts)
	return out
}

// isChargeDay aplica "a cada 15 dias, e o dia que importa é o 16".
// Dia 1 = data de CycleStart. Dia 16 = essa data + 15 dias de calendário.
// O próximo cai no dia 31, depois 46: (dia-1) divisível por 15, dia >= 16.
// Dia 1 não cobra. O enunciado ancorou a falha no 16º dia do ciclo.
func isChargeDay(cycleStart, now time.Time) bool {
	day := cycleDay(cycleStart, now)
	return day >= 16 && (day-1)%15 == 0
}

// cycleDay conta dia de calendário, não 15*24h. O horário do CycleStart
// (09:00, 23:00) não pode empurrar o "dia 16" para o dia seguinte, e
// horário de verão não pode encolher o ciclo.
func cycleDay(cycleStart, now time.Time) int {
	loc := now.Location()
	start := cycleStart.In(loc)
	current := now.In(loc)
	startDate := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc)
	nowDate := time.Date(current.Year(), current.Month(), current.Day(), 0, 0, 0, 0, loc)
	return int(nowDate.Sub(startDate).Hours()/24) + 1
}
