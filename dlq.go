package logmanager

import "time"

// RunDLQ é um tick da fila simulada. O chamador passa o relógio;
// o serviço não dorme até as 6h.
//
// Fora de 6, 8, 10, 12 e 14 a run é gravada como ignorada e o
// gateway não é chamado. Dentro da grade, cada item ainda não
// alertado toma um Pay. Sucesso tira da fila e marca pago — a
// DLQ existe para recuperar, não para abandonar. Falha soma
// DLQAttempts. Na quinta falha sai um alerta e alerted impede
// repetir o aviso nas runs seguintes.
//
// A cópia de pending existe porque o sucesso remove a chave da
// fila no meio do laço. Iterar o slice vivo pularia o próximo item.
func (s *BillingService) RunDLQ(at time.Time) (DLQRunState, error) {
	run := DLQRunState{Hour: at.Hour(), Status: DLQStatusConcluida}
	if !dlqSlot(at.Hour()) {
		run.Status = DLQStatusIgnorada
		s.runs = append(s.runs, run)
		return run, nil
	}

	pending := append([]string(nil), s.queue...)
	for _, key := range pending {
		rec := s.byKey[key]
		if rec == nil || !rec.inDLQ || rec.state.Status == PaymentStatusPago {
			continue
		}
		// Já avisamos o usuário ou o financeiro. Continuar o Pay aqui
		// cobraria de novo a cada duas horas sem pedido para isso.
		if rec.alerted {
			continue
		}
		ok, err := s.gw.Pay(rec.orderID, rec.amount)
		if err == nil && ok {
			rec.state.Status = PaymentStatusPago
			rec.inDLQ = false
			s.removeQueue(key)
			continue
		}
		rec.state.DLQAttempts++
		if rec.state.DLQAttempts >= 5 && !rec.alerted {
			s.alerts = append(s.alerts, alertFor(rec))
			rec.alerted = true
		}
	}

	s.runs = append(s.runs, run)
	return run, nil
}

// alertFor escolhe um canal. Telefone → SMS. Senão e-mail → e-mail
// do motorista. Sem os dois → financeiro, levando a chave para o
// time achar o pagamento. A mensagem do usuário é a do pedido:
// falhou, entre em contato. Um registro só; quem chama não manda os três.
func alertFor(rec *paymentRecord) ContactAlert {
	const userMsg = "Falha. Entre em contato"
	switch {
	case rec.phone != "":
		return ContactAlert{Channel: AlertSMS, To: rec.phone, Message: userMsg}
	case rec.email != "":
		return ContactAlert{Channel: AlertEmail, To: rec.email, Message: userMsg}
	default:
		return ContactAlert{
			Channel: AlertFinanceiro,
			To:      "financeiro",
			Message: "Alerta financeiro: pagamento " + rec.state.IdempotencyKey + " esgotou a DLQ. " + userMsg,
		}
	}
}

// dlqSlot é a grade pedida. Cinco horários = cinco tentativas da fila
// no dia seguinte ao fracasso. 7h, 9h, 15h ficam de fora de propósito.
func dlqSlot(hour int) bool {
	switch hour {
	case 6, 8, 10, 12, 14:
		return true
	default:
		return false
	}
}

func (s *BillingService) removeQueue(key string) {
	out := make([]string, 0, len(s.queue))
	for _, k := range s.queue {
		if k != key {
			out = append(out, k)
		}
	}
	s.queue = out
}
