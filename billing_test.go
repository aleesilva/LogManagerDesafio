package logmanager

// Estes testes são o contrato do pedido, na ordem em que o dinheiro anda:
//
//  1. Config só aceita retry 3, 4 ou 5.
//  2. No dia 16, falha do gateway devolve processamento, tenta o teto,
//     grava a chave userID+orderID e não cobra de novo no replay.
//  3. Esgotou o teto → o pagamento está na DLQ. Sucesso imediato não entra.
//  4. A fila só cobra às 6, 8, 10, 12 e 14. Fora disso a run fica ignorada.
//  5. A 5ª run ainda em falha manda um alerta (e-mail, SMS ou financeiro)
//     e não manda o segundo.
//  6. Se uma run da DLQ consegue pagar, sai da fila, fica pago, um débito só.
//
// O relógio é fixo: dia 16 = CycleStart + 15 dias. A run da DLQ usa o
// dia seguinte, nos horários da grade. Gateway falso não fala com rede.

import (
	"errors"
	"testing"
	"time"
)

// day16 é o 16º dia do ciclo: a data de início conta como dia 1,
// então somar 15 dias de calendário cai no dia em que a falha
// tem que virar processamento.
func day16(cycle time.Time) time.Time {
	return cycle.AddDate(0, 0, 15)
}

func atHour(day time.Time, hour int) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, day.Location())
}

// failGateway segura o gateway externo. fail=true nunca aceita:
// serve para provar retry, DLQ e alerta. fail=false aceita na hora:
// serve para provar que sucesso não entra na fila e não paga duas vezes.
type failGateway struct {
	calls map[string]int
	paid  []payment
	fail  bool
}

func newFailGateway(fail bool) *failGateway {
	return &failGateway{calls: map[string]int{}, fail: fail}
}

func (g *failGateway) Pay(orderID string, amount float64) (bool, error) {
	g.calls[orderID]++
	if g.fail {
		return false, errors.New("gateway down")
	}
	g.paid = append(g.paid, payment{orderID: orderID, amount: amount})
	return true, nil
}

func (g *failGateway) paidAmounts(orderID string) []float64 {
	var out []float64
	for _, p := range g.paid {
		if p.orderID == orderID {
			out = append(out, p.amount)
		}
	}
	return out
}

// failNGateway falha as primeiras N chamadas e aceita a seguinte.
// É o caso "o retry rápido esgota, a primeira run da DLQ recupera".
type failNGateway struct {
	failFirst int
	calls     int
	paid      []payment
}

func (g *failNGateway) Pay(orderID string, amount float64) (bool, error) {
	g.calls++
	if g.calls <= g.failFirst {
		return false, errors.New("gateway down")
	}
	g.paid = append(g.paid, payment{orderID: orderID, amount: amount})
	return true, nil
}

func newBillingAt(t *testing.T, gw PaymentGateway, max int, now time.Time) *BillingService {
	t.Helper()
	svc, err := NewBillingService(gw, PaymentConfig{MaxAttempts: max}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// 0, 2 e 6 ficam de fora. O pedido abriu só a faixa 3..5.
func TestCharge_ConfigForaDe3a5Rejeitada(t *testing.T) {
	gw := newFailGateway(true)
	now := func() time.Time { return time.Now() }
	for _, max := range []int{0, 2, 6} {
		_, err := NewBillingService(gw, PaymentConfig{MaxAttempts: max}, now)
		if err == nil {
			t.Fatalf("MaxAttempts=%d want error", max)
		}
	}
}

// Dia 16 com gateway sempre ruim: status processamento, 5 tentativas,
// chave user-1PED-100, zero pagamento capturado, replay não chama
// Pay de novo, e o item já está na DLQ.
func TestCharge_Dia16Falha_StatusProcessamentoEIdempotencia(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := newFailGateway(true)
	svc := newBillingAt(t, gw, 5, day16(cycle))

	got, err := svc.Charge(ChargeRequest{
		UserID:     "user-1",
		OrderID:    "PED-100",
		Amount:     15.00,
		CycleStart: cycle,
		Email:      "motorista@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != PaymentStatusProcessamento {
		t.Fatalf("status=%q want %q", got.Status, PaymentStatusProcessamento)
	}
	if got.IdempotencyKey != "user-1PED-100" {
		t.Fatalf("key=%q want user-1PED-100", got.IdempotencyKey)
	}
	if got.Attempts != 5 {
		t.Fatalf("attempts=%d want 5", got.Attempts)
	}
	if gw.calls["PED-100"] != 5 {
		t.Fatalf("gateway calls=%d want 5 retries", gw.calls["PED-100"])
	}
	if len(gw.paidAmounts("PED-100")) != 0 {
		t.Fatalf("paid=%v want none while processamento", gw.paidAmounts("PED-100"))
	}

	again, err := svc.Charge(ChargeRequest{
		UserID:     "user-1",
		OrderID:    "PED-100",
		Amount:     15.00,
		CycleStart: cycle,
		Email:      "motorista@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != PaymentStatusProcessamento {
		t.Fatalf("replay status=%q want processamento", again.Status)
	}
	if gw.calls["PED-100"] != 5 {
		t.Fatalf("replay gateway calls=%d want 5 (sem nova cobrança)", gw.calls["PED-100"])
	}
	if len(svc.DLQ()) != 1 {
		t.Fatalf("dlq=%d want 1", len(svc.DLQ()))
	}
}

// O mesmo fracasso com MaxAttempts=3 chama o gateway 3 vezes, não 5,
// e mesmo assim enfileira. Prova que o teto é a config.
func TestCharge_RetryParametrizavel3(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := newFailGateway(true)
	svc := newBillingAt(t, gw, 3, day16(cycle))

	got, err := svc.Charge(ChargeRequest{
		UserID:     "user-9",
		OrderID:    "PED-900",
		Amount:     9,
		CycleStart: cycle,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != PaymentStatusProcessamento {
		t.Fatalf("status=%q want processamento", got.Status)
	}
	if gw.calls["PED-900"] != 3 {
		t.Fatalf("gateway calls=%d want 3", gw.calls["PED-900"])
	}
	if len(svc.DLQ()) != 1 {
		t.Fatalf("dlq=%d want 1 after max retries", len(svc.DLQ()))
	}
}

// Gateway aceita na primeira. Status pago, uma captura de 15, DLQ vazia.
// O segundo Charge é o webhook repetido: não pode gerar outro débito.
func TestCharge_SucessoNaoEntraDLQNemPagaDeNovo(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := newFailGateway(false)
	svc := newBillingAt(t, gw, 5, day16(cycle))
	req := ChargeRequest{
		UserID:     "user-1",
		OrderID:    "PED-100",
		Amount:     15,
		CycleStart: cycle,
		Email:      "motorista@example.com",
	}

	got, err := svc.Charge(req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != PaymentStatusPago {
		t.Fatalf("status=%q want %q", got.Status, PaymentStatusPago)
	}
	if _, err := svc.Charge(req); err != nil {
		t.Fatal(err)
	}
	if gw.calls["PED-100"] != 1 {
		t.Fatalf("calls=%d want 1 (idempotencia)", gw.calls["PED-100"])
	}
	paid := gw.paidAmounts("PED-100")
	if len(paid) != 1 || paid[0] != 15 {
		t.Fatalf("paid=%v want [15] once", paid)
	}
	if len(svc.DLQ()) != 0 {
		t.Fatalf("dlq=%d want 0", len(svc.DLQ()))
	}
}

// 7h não está na grade. A run fica ignorada e o número de Pay
// continua o do retry rápido (5). A fila não "aproveita" para cobrar.
func TestDLQ_ForaDoHorarioIgnoraENaoRetenta(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := newFailGateway(true)
	svc := newBillingAt(t, gw, 5, day16(cycle))
	if _, err := svc.Charge(ChargeRequest{
		UserID: "user-1", OrderID: "PED-100", Amount: 15, CycleStart: cycle, Email: "a@b.c",
	}); err != nil {
		t.Fatal(err)
	}

	next := day16(cycle).AddDate(0, 0, 1)
	run, err := svc.RunDLQ(atHour(next, 7))
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != DLQStatusIgnorada {
		t.Fatalf("status=%q want %q", run.Status, DLQStatusIgnorada)
	}
	if run.Hour != 7 {
		t.Fatalf("hour=%d want 7", run.Hour)
	}
	if gw.calls["PED-100"] != 5 {
		t.Fatalf("calls=%d want 5 (dlq fora de horario nao cobra)", gw.calls["PED-100"])
	}
	if len(svc.Runs()) != 1 || svc.Runs()[0].Status != DLQStatusIgnorada {
		t.Fatalf("runs=%v want 1 ignorada", svc.Runs())
	}
}

// No dia seguinte, 6, 8, 10 e 12 rodam e ainda não avisam ninguém.
// Às 14h, a 5ª falha da DLQ manda um e-mail. O pagamento segue
// processamento dentro da fila. Uma 6ª passagem (outro 6h) não
// manda o segundo alerta.
func TestDLQ_QuintaRodadaAindaFalha_AlertaEStatusDaRun(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := newFailGateway(true)
	svc := newBillingAt(t, gw, 5, day16(cycle))
	if _, err := svc.Charge(ChargeRequest{
		UserID: "user-1", OrderID: "PED-100", Amount: 15, CycleStart: cycle, Email: "motorista@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	next := day16(cycle).AddDate(0, 0, 1)
	slots := []int{6, 8, 10, 12, 14}
	for i, hour := range slots {
		run, err := svc.RunDLQ(atHour(next, hour))
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != DLQStatusConcluida {
			t.Fatalf("hour %d status=%q want %q", hour, run.Status, DLQStatusConcluida)
		}
		if run.Hour != hour {
			t.Fatalf("run hour=%d want %d", run.Hour, hour)
		}
		if i < len(slots)-1 && len(svc.Alerts()) != 0 {
			t.Fatalf("hour %d alerts=%d want 0 antes da 5a rodada", hour, len(svc.Alerts()))
		}
	}

	alerts := svc.Alerts()
	if len(alerts) != 1 {
		t.Fatalf("alerts=%d want 1", len(alerts))
	}
	if alerts[0].Channel != AlertEmail {
		t.Fatalf("channel=%q want %q", alerts[0].Channel, AlertEmail)
	}
	if alerts[0].To != "motorista@example.com" {
		t.Fatalf("to=%q", alerts[0].To)
	}
	if alerts[0].Message == "" {
		t.Fatal("empty alert message")
	}

	dlq := svc.DLQ()
	if len(dlq) != 1 {
		t.Fatalf("dlq=%d want 1", len(dlq))
	}
	if dlq[0].Status != PaymentStatusProcessamento {
		t.Fatalf("dlq status=%q want processamento", dlq[0].Status)
	}
	if dlq[0].DLQAttempts != 5 {
		t.Fatalf("dlq attempts=%d want 5", dlq[0].DLQAttempts)
	}

	runs := svc.Runs()
	if len(runs) != 5 {
		t.Fatalf("runs=%d want 5", len(runs))
	}
	for _, run := range runs {
		if run.Status != DLQStatusConcluida {
			t.Fatalf("run %d status=%q want concluida", run.Hour, run.Status)
		}
	}

	if _, err := svc.RunDLQ(atHour(next, 6)); err != nil {
		t.Fatal(err)
	}
	if len(svc.Alerts()) != 1 {
		t.Fatalf("alerts=%d want 1 (sem spam)", len(svc.Alerts()))
	}
}

// Mesma 5ª run, canal diferente. Com telefone, SMS para o número.
// Sem telefone e sem e-mail, o alerta vai para o financeiro —
// não há usuário para "entrar em contato".
func TestDLQ_QuintaRodadaSMSOuFinanceiro(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	next := day16(cycle).AddDate(0, 0, 1)
	slots := []int{6, 8, 10, 12, 14}

	t.Run("sms", func(t *testing.T) {
		gw := newFailGateway(true)
		svc := newBillingAt(t, gw, 3, day16(cycle))
		_, err := svc.Charge(ChargeRequest{
			UserID: "user-2", OrderID: "PED-200", Amount: 8, CycleStart: cycle, Phone: "+5511999999999",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, hour := range slots {
			if _, err := svc.RunDLQ(atHour(next, hour)); err != nil {
				t.Fatal(err)
			}
		}
		alerts := svc.Alerts()
		if len(alerts) != 1 || alerts[0].Channel != AlertSMS || alerts[0].To != "+5511999999999" {
			t.Fatalf("alerts=%+v want 1 sms", alerts)
		}
	})

	t.Run("financeiro", func(t *testing.T) {
		gw := newFailGateway(true)
		svc := newBillingAt(t, gw, 3, day16(cycle))
		_, err := svc.Charge(ChargeRequest{
			UserID: "user-3", OrderID: "PED-300", Amount: 20, CycleStart: cycle,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, hour := range slots {
			if _, err := svc.RunDLQ(atHour(next, hour)); err != nil {
				t.Fatal(err)
			}
		}
		alerts := svc.Alerts()
		if len(alerts) != 1 || alerts[0].Channel != AlertFinanceiro {
			t.Fatalf("alerts=%+v want 1 financeiro", alerts)
		}
	})
}

// Três falhas imediatas deixam o pagamento em processamento na DLQ.
// A run das 6h acha o gateway são, marca pago, esvazia a fila e não
// alerta. O Charge seguinte vê a chave e não debita outra vez.
func TestDLQ_RunRecuperaPagamentoUmaVez(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := &failNGateway{failFirst: 3}
	svc := newBillingAt(t, gw, 3, day16(cycle))

	got, err := svc.Charge(ChargeRequest{
		UserID: "user-1", OrderID: "PED-100", Amount: 15, CycleStart: cycle, Email: "a@b.c",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != PaymentStatusProcessamento {
		t.Fatalf("status=%q want processamento", got.Status)
	}
	if len(svc.DLQ()) != 1 {
		t.Fatalf("dlq=%d want 1", len(svc.DLQ()))
	}

	next := day16(cycle).AddDate(0, 0, 1)
	run, err := svc.RunDLQ(atHour(next, 6))
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != DLQStatusConcluida {
		t.Fatalf("status=%q want concluida", run.Status)
	}
	if len(svc.DLQ()) != 0 {
		t.Fatalf("dlq=%d want 0 after pay", len(svc.DLQ()))
	}
	if len(gw.paid) != 1 || gw.paid[0].orderID != "PED-100" || gw.paid[0].amount != 15 {
		t.Fatalf("paid=%v want one PED-100 15", gw.paid)
	}
	if len(svc.Alerts()) != 0 {
		t.Fatalf("alerts=%d want 0", len(svc.Alerts()))
	}

	replay, err := svc.Charge(ChargeRequest{
		UserID: "user-1", OrderID: "PED-100", Amount: 15, CycleStart: cycle, Email: "a@b.c",
	})
	if err != nil {
		t.Fatal(err)
	}
	if replay.Status != PaymentStatusPago {
		t.Fatalf("status=%q want pago", replay.Status)
	}
	if len(gw.paid) != 1 {
		t.Fatalf("paid=%d want 1 after replay", len(gw.paid))
	}
}
