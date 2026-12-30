package rabbit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Publisher interface para publicar mensajes
type Publisher interface {
	Publish(ctx context.Context, exchange, routingKey string, body any) error
	PublishWithPriority(ctx context.Context, exchange, routingKey string, body any, priority uint8) error
	Close() error
}

// RabbitMQPublisher implementación de Publisher para RabbitMQ
//
//nolint:revive // Nombre mantenido por compatibilidad de API
type RabbitMQPublisher struct {
	conn *Connection
}

// NewPublisher crea un nuevo Publisher
func NewPublisher(conn *Connection) Publisher {
	return &RabbitMQPublisher{
		conn: conn,
	}
}

// Publish publica un mensaje en un exchange con routing key
func (p *RabbitMQPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	return p.PublishWithPriority(ctx, exchange, routingKey, body, 0)
}

// PublishWithPriority publica un mensaje con prioridad específica
//
//nolint:contextcheck // ctx puede ser nil y se reemplaza con Background, es comportamiento intencional
func (p *RabbitMQPublisher) PublishWithPriority(ctx context.Context, exchange, routingKey string, body any, priority uint8) error {
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("failed to publish message: %w", err)
	}

	// Serializar el body a JSON
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	// Crear mensaje
	msg := amqp.Publishing{
		ContentType:  "application/json",
		Body:         bodyBytes,
		DeliveryMode: amqp.Persistent, // Persistent message
		Timestamp:    time.Now(),
		Priority:     priority,
	}

	// Publicar con contexto
	ch := p.conn.currentPublishChannel()
	if ch == nil {
		return fmt.Errorf("failed to publish message: %w", amqp.ErrClosed)
	}

	err = ch.PublishWithContext(
		ctx,
		exchange,
		routingKey,
		false, // mandatory
		false, // immediate
		msg,
	)
	if err == nil {
		return nil
	}

	if !p.shouldRepair(ctx, err) {
		return fmt.Errorf("failed to publish message: %w", err)
	}

	repairedCh, repairErr := p.conn.repairPublishChannel(ch, exchange, routingKey)
	if repairErr != nil {
		return wrapPublishError(err, repairErr)
	}

	// Revalidar ctx tras esperar el candado y reparar: PublishWithContext no lo hace.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return wrapPublishError(err, ctxErr)
	}

	if retryErr := repairedCh.PublishWithContext(
		ctx,
		exchange,
		routingKey,
		false, // mandatory
		false, // immediate
		msg,
	); retryErr != nil {
		return wrapPublishError(err, retryErr)
	}

	return nil
}

func (p *RabbitMQPublisher) shouldRepair(ctx context.Context, err error) bool {
	return errors.Is(err, amqp.ErrClosed) &&
		p.conn.canRepairChannel() &&
		!p.conn.isConnClosedForRepair() &&
		ctx.Err() == nil
}

// wrapPublishError conserva el prefijo del contrato, la causa real y errors.Is(..., amqp.ErrClosed).
func wrapPublishError(origErr, cause error) error {
	if errors.Is(cause, amqp.ErrClosed) {
		return fmt.Errorf("failed to publish message: %w", cause)
	}
	return fmt.Errorf("failed to publish message: %w: %w", cause, origErr)
}

// Close cierra el publisher (mantiene la conexión abierta)
func (p *RabbitMQPublisher) Close() error {
	// El publisher no cierra la conexión, eso lo maneja el caller
	return nil
}
