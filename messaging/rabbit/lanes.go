package rabbit

import (
	"errors"
	"fmt"
	"slices"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	defaultDeadLetterExchange       = "edugo_dlx"
	defaultLaneMaxPriority    int32 = 10
)

// Lane describe una cola de trabajo y su enrutamiento en RabbitMQ.
type Lane struct {
	Name               string
	Exchange           string
	RoutingKey         string
	Queue              string
	DeadLetterExchange string
	DeadLetterQueue    string
}

// EduGoLanes devuelve una copia nueva con los cuatro carriles compartidos de EduGo.
func EduGoLanes() []Lane {
	return []Lane{
		{
			Name:               "review",
			Exchange:           "edugo.assessments",
			RoutingKey:         "attempt.review_requested",
			Queue:              "edugo.attempt.review_requested",
			DeadLetterExchange: defaultDeadLetterExchange,
			DeadLetterQueue:    "edugo.attempt.review_requested.dlq",
		},
		{
			Name:               "prep",
			Exchange:           "edugo.assessments",
			RoutingKey:         "question.prep_requested",
			Queue:              "edugo.question.prep_requested",
			DeadLetterExchange: defaultDeadLetterExchange,
			DeadLetterQueue:    "edugo.question.prep_requested.dlq",
		},
		{
			Name:               "material",
			Exchange:           "edugo.materials",
			RoutingKey:         "material.assessment_requested",
			Queue:              "edugo.material.assessment.requested",
			DeadLetterExchange: defaultDeadLetterExchange,
			DeadLetterQueue:    "edugo.material.assessment.requested.dlq",
		},
		{
			Name:               "section_text",
			Exchange:           "edugo.materials",
			RoutingKey:         "section.text_requested",
			Queue:              "edugo.section.text_requested",
			DeadLetterExchange: defaultDeadLetterExchange,
			DeadLetterQueue:    "edugo.section.text_requested.dlq",
		},
	}
}

// EnsureLanes declara los intercambios, colas y enlaces recibidos y recuerda la lista
// para repetirla al reconectar o reparar el canal.
func (c *Connection) EnsureLanes(lanes []Lane) error {
	if c == nil {
		return fmt.Errorf("cannot ensure lanes: connection is nil")
	}

	c.topoMu.Lock()
	defer c.topoMu.Unlock()

	copied := slices.Clone(lanes)
	// Guardar la lista incluso si la conexion esta cerrada para declararla al reconectar.
	c.mu.Lock()
	c.lanes = copied
	conn := c.conn
	c.mu.Unlock()

	if conn == nil || conn.IsClosed() {
		return fmt.Errorf("cannot ensure lanes: %w", amqp.ErrClosed)
	}

	return declareLanesOnConn(conn, copied)
}

func declareLanesOnConn(conn *amqp.Connection, lanes []Lane) error {
	var errs []error
	for _, lane := range lanes {
		if err := declareLane(conn, lane); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// declareLane abre un canal temporal por carril para que un rechazo del broker
// cierre solo ese canal sin afectar al canal de publicacion ni a los demas carriles.
func declareLane(conn *amqp.Connection, lane Lane) error {
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("lane %s (queue %s): failed to open channel: %w", lane.Name, lane.Queue, err)
	}
	defer func() { _ = ch.Close() }() //nolint:errcheck // cierre de canal temporal tras declarar el carril

	if err := ch.ExchangeDeclare(
		lane.Exchange,
		"topic",
		true,  // durable
		false, // auto-deleted
		false, // internal
		false, // no-wait
		nil,
	); err != nil {
		return fmt.Errorf("lane %s (queue %s): failed to declare exchange %s: %w", lane.Name, lane.Queue, lane.Exchange, err)
	}

	if _, err := ch.QueueDeclare(
		lane.Queue,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		amqp.Table{
			"x-max-priority":            defaultLaneMaxPriority,
			"x-dead-letter-exchange":    lane.DeadLetterExchange,
			"x-dead-letter-routing-key": lane.DeadLetterQueue,
		},
	); err != nil {
		return fmt.Errorf("lane %s (queue %s): failed to declare queue: %w", lane.Name, lane.Queue, err)
	}

	if err := ch.QueueBind(
		lane.Queue,
		lane.RoutingKey,
		lane.Exchange,
		false, // no-wait
		nil,
	); err != nil {
		return fmt.Errorf("lane %s (queue %s): failed to bind queue: %w", lane.Name, lane.Queue, err)
	}

	return nil
}
