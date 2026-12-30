//go:build integration

//nolint:errcheck // Tests: errores de Close() en cleanup se ignoran intencionalmente
package rabbit

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func waitOnCloseCh(t *testing.T, closeCh <-chan *amqp.Error) *amqp.Error {
	t.Helper()
	select {
	case amqpErr, ok := <-closeCh:
		require.True(t, ok, "NotifyClose cerro sin error de broker")
		require.NotNil(t, amqpErr)
		return amqpErr
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando NotifyClose del canal")
		return nil
	}
}

func TestPublisherRepairIntegration_DeletedExchangeReopensWithoutReconnect(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	parsedURL, err := url.Parse(connectionString)
	require.NoError(t, err)
	brokerPassword, _ := parsedURL.User.Password()

	conn, err := ConnectWithReconnect(connectionString, DefaultReconnectConfig())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	var logMu sync.Mutex
	var logs []string
	conn.SetLogger(func(msg string, args ...any) {
		logMu.Lock()
		logs = append(logs, formatLogArgs(msg, args...))
		logMu.Unlock()
	})

	lanes := EduGoLanes()
	target := lanes[3] // section_text -> edugo.materials
	require.NoError(t, conn.EnsureLanes(lanes))

	rawConnBefore := conn.GetConnection()
	chBefore := conn.GetChannel()
	closeCh := chBefore.NotifyClose(make(chan *amqp.Error, 1))

	// Borrar el intercambio manteniendo viva la conexion.
	deleteExchangeIfExists(t, container, target.Exchange)

	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	const bodyMarker = "cuerpo-confidencial-no-loguear-19f"
	ctx := context.Background()
	// Primer mensaje: provoca el 404 y se pierde.
	require.NoError(t, pub.Publish(ctx, target.Exchange, target.RoutingKey, laneProbePayload{
		Lane:   target.Name,
		Seq:    1,
		Marker: bodyMarker,
	}))

	closeErr := waitOnCloseCh(t, closeCh)
	assert.Equal(t, 404, closeErr.Code)

	// Segundo mensaje: debe reabrir el canal, redeclarar y llegar una sola vez sin reconectar.
	want := laneProbePayload{Lane: target.Name, Seq: 2, Marker: bodyMarker}
	require.NoError(t, pub.Publish(ctx, target.Exchange, target.RoutingKey, want))

	assert.Same(t, rawConnBefore, conn.GetConnection(), "la conexion AMQP debe ser la misma (sin reconexion)")
	assert.NotSame(t, chBefore, conn.GetChannel(), "el canal de publicacion debe haberse reabierto")
	assert.False(t, conn.GetChannel().IsClosed())

	waitForAtLeastOneMessage(t, container, target.Queue)
	consumeExactPayload(t, container, target.Queue, want)

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	assert.Contains(t, joined, "canal RabbitMQ reabierto")
	assert.NotContains(t, joined, connectionString)
	assert.NotContains(t, joined, parsedURL.Host)
	if brokerPassword != "" {
		assert.NotContains(t, joined, brokerPassword)
	}
	assert.NotContains(t, joined, bodyMarker)
}

func TestPublisherRepairIntegration_InitialDeclareFailed_NextPublishRecovers(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	lanes := EduGoLanes()
	target := lanes[3] // section_text -> edugo.materials

	// Provocar fallo en la primera declaracion: exchange existente con tipo incompatible.
	adminCh, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = adminCh.Close() }()
	require.NoError(t, adminCh.ExchangeDeclare(target.Exchange, "direct", true, false, false, false, nil))

	conn, err := ConnectWithReconnect(connectionString, DefaultReconnectConfig())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// Falla EnsureLanes inicial, pero recuerda la lista.
	require.Error(t, conn.EnsureLanes(lanes))

	// Quitar el exchange incompatible para que falte el intercambio.
	deleteExchangeIfExists(t, container, target.Exchange)

	closeCh := conn.GetChannel().NotifyClose(make(chan *amqp.Error, 1))
	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	ctx := context.Background()
	require.NoError(t, pub.Publish(ctx, target.Exchange, target.RoutingKey, laneProbePayload{Lane: target.Name, Seq: 1}))
	closeErr := waitOnCloseCh(t, closeCh)
	assert.Equal(t, 404, closeErr.Code)

	// La siguiente publicacion crea el exchange y la cola, y entrega el mensaje.
	want := laneProbePayload{Lane: target.Name, Seq: 2}
	require.NoError(t, pub.Publish(ctx, target.Exchange, target.RoutingKey, want))

	waitForAtLeastOneMessage(t, container, target.Queue)
	consumeExactPayload(t, container, target.Queue, want)
}

func TestPublisherRepairIntegration_UnknownExchangeErrorsAndKnownExchangeStillWorks(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	conn, err := ConnectWithReconnect(connectionString, DefaultReconnectConfig())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	lanes := EduGoLanes()
	target := lanes[3] // section_text
	require.NoError(t, conn.EnsureLanes(lanes))

	closeCh := conn.GetChannel().NotifyClose(make(chan *amqp.Error, 1))
	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	const unknownExchange = "edugo.nonexistent.exchange"
	ctx := context.Background()

	// Publicar a un intercambio fuera de la lista provoca cierre del canal (404).
	require.NoError(t, pub.Publish(ctx, unknownExchange, "unknown.key", laneProbePayload{Lane: "unknown", Seq: 1}))
	closeErr := waitOnCloseCh(t, closeCh)
	assert.Equal(t, 404, closeErr.Code)

	// La siguiente publicacion al mismo intercambio inexistente debe devolver error del contrato.
	err = pub.Publish(ctx, unknownExchange, "unknown.key", laneProbePayload{Lane: "unknown", Seq: 2})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish message")
	assert.ErrorIs(t, err, amqp.ErrClosed)
	assert.False(t, conn.GetChannel().IsClosed(), "el canal reabierto debe seguir abierto tras comprobar exchange inexistente")

	// Luego publicar a un intercambio que si esta en la lista debe funcionar bien.
	want := laneProbePayload{Lane: target.Name, Seq: 3}
	require.NoError(t, pub.Publish(ctx, target.Exchange, target.RoutingKey, want))

	waitForAtLeastOneMessage(t, container, target.Queue)
	consumeExactPayload(t, container, target.Queue, want)
}
