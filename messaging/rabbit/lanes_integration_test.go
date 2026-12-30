//go:build integration

package rabbit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/testing/containers"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const laneTestTimeout = 10 * time.Second

type laneProbePayload struct {
	Lane string `json:"lane"`
	Seq  int    `json:"seq"`
}

func cleanupEduGoLanes(t *testing.T, container *containers.RabbitMQContainer) {
	t.Helper()

	exchanges := make(map[string]struct{})
	for _, lane := range EduGoLanes() {
		exchanges[lane.Exchange] = struct{}{}
		deleteQueueIfExists(t, container, lane.Queue)
		deleteQueueIfExists(t, container, lane.DeadLetterQueue)
	}
	for ex := range exchanges {
		deleteExchangeIfExists(t, container, ex)
	}
	deleteExchangeIfExists(t, container, "edugo_dlx")
}

func deleteQueueIfExists(t *testing.T, container *containers.RabbitMQContainer, queue string) {
	t.Helper()
	ch, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	_, _ = ch.QueueDelete(queue, false, false, false) //nolint:errcheck // cleanup best-effort si no existe
}

func deleteExchangeIfExists(t *testing.T, container *containers.RabbitMQContainer, exchange string) {
	t.Helper()
	ch, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	_ = ch.ExchangeDelete(exchange, false, false) //nolint:errcheck // cleanup best-effort si no existe
}

func queueExistsPassive(t *testing.T, container *containers.RabbitMQContainer, queue string) (amqp.Queue, bool) {
	t.Helper()
	ch, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	qInfo, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
	if err != nil {
		return amqp.Queue{}, false
	}
	return qInfo, true
}

func consumeExactPayload(t *testing.T, container *containers.RabbitMQContainer, queue string, expected laneProbePayload) {
	t.Helper()

	ch, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	deliveries, err := ch.Consume(queue, "", false, false, false, false, nil)
	require.NoError(t, err)

	select {
	case msg, ok := <-deliveries:
		require.True(t, ok, "canal de entregas cerrado antes de recibir mensaje en %s", queue)
		var got laneProbePayload
		require.NoError(t, json.Unmarshal(msg.Body, &got))
		assert.Equal(t, expected, got, "payload distinto en cola %s", queue)
		require.NoError(t, msg.Ack(false))
	case <-time.After(laneTestTimeout):
		t.Fatalf("timeout esperando mensaje en cola %s", queue)
	}

	// Verificar que no llego ningun duplicado.
	qInfo, exists := queueExistsPassive(t, container, queue)
	require.True(t, exists)
	assert.Equal(t, 0, qInfo.Messages, "la cola %s debe quedar vacia tras consumir el unico mensaje", queue)
}

// amqpTCPProxy permite cortar una conexion TCP real hacia el broker de prueba.
type amqpTCPProxy struct {
	targetAddr string
	listener   net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func newAMQPTCPProxy(t *testing.T, amqpURL string) (*amqpTCPProxy, string) {
	t.Helper()

	parsed, err := url.Parse(amqpURL)
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	p := &amqpTCPProxy{
		targetAddr: parsed.Host,
		listener:   ln,
		conns:      make(map[net.Conn]struct{}),
	}

	go p.serve()
	t.Cleanup(p.Close)

	proxied := *parsed
	proxied.Host = ln.Addr().String()
	return p, proxied.String()
}

func (p *amqpTCPProxy) serve() {
	for {
		clientConn, err := p.listener.Accept()
		if err != nil {
			return
		}

		upstreamConn, err := net.DialTimeout("tcp", p.targetAddr, 5*time.Second)
		if err != nil {
			_ = clientConn.Close()
			continue
		}

		p.track(clientConn, upstreamConn)
		go p.pipe(clientConn, upstreamConn)
		go p.pipe(upstreamConn, clientConn)
	}
}

func (p *amqpTCPProxy) track(a, b net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = a.Close()
		_ = b.Close()
		return
	}
	p.conns[a] = struct{}{}
	p.conns[b] = struct{}{}
}

func (p *amqpTCPProxy) pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src) //nolint:errcheck // copia termina al cortar conexion
	_ = dst.Close()
	_ = src.Close()
	p.mu.Lock()
	delete(p.conns, dst)
	delete(p.conns, src)
	p.mu.Unlock()
}

func (p *amqpTCPProxy) DropActive() {
	p.mu.Lock()
	active := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		active = append(active, c)
	}
	p.mu.Unlock()

	for _, c := range active {
		_ = c.Close()
	}
}

func (p *amqpTCPProxy) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.listener.Close()
	p.DropActive()
}

func TestEnsureLanes_PreventsMessageLossWithoutConsumer(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	conn, err := Connect(connectionString)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	lanes := EduGoLanes()
	require.NoError(t, conn.EnsureLanes(lanes))

	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	ctx := context.Background()
	for i, lane := range lanes {
		payload := laneProbePayload{Lane: lane.Name, Seq: i + 1}
		require.NoError(t, pub.Publish(ctx, lane.Exchange, lane.RoutingKey, payload))
	}

	for i, lane := range lanes {
		waitForQueueMessages(t, container, lane.Queue, 1, laneTestTimeout)
		consumeExactPayload(t, container, lane.Queue, laneProbePayload{Lane: lane.Name, Seq: i + 1})
	}
}

func TestEnsureLanes_IdempotentAndCompatibleWithWorkerDeclaration(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	// Declarar manualmente los intercambios y colas con el mismo formato/tipos del worker actual.
	adminCh, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = adminCh.Close() }()

	require.NoError(t, adminCh.ExchangeDeclare("edugo.assessments", "topic", true, false, false, false, nil))
	require.NoError(t, adminCh.ExchangeDeclare("edugo.materials", "topic", true, false, false, false, nil))

	for _, lane := range EduGoLanes()[:3] {
		_, err = adminCh.QueueDeclare(
			lane.Queue,
			true,
			false,
			false,
			false,
			amqp.Table{
				"x-max-priority":            10,
				"x-dead-letter-exchange":    lane.DeadLetterExchange,
				"x-dead-letter-routing-key": lane.DeadLetterQueue,
			},
		)
		require.NoError(t, err)
		require.NoError(t, adminCh.QueueBind(lane.Queue, lane.RoutingKey, lane.Exchange, false, nil))
	}

	conn, err := Connect(connectionString)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// Primera y segunda llamada de EnsureLanes deben ser idempotentes sin error.
	require.NoError(t, conn.EnsureLanes(EduGoLanes()))
	require.NoError(t, conn.EnsureLanes(EduGoLanes()))

	for _, lane := range EduGoLanes() {
		_, exists := queueExistsPassive(t, container, lane.Queue)
		assert.True(t, exists, "cola %s debe existir", lane.Queue)

		_, dlqExists := queueExistsPassive(t, container, lane.DeadLetterQueue)
		assert.False(t, dlqExists, "EnsureLanes no debe crear la DLQ %s", lane.DeadLetterQueue)
	}
}

func TestEnsureLanes_ConflictingQueueIsolatesErrorAndKeepsPublishChannelAlive(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	lanes := EduGoLanes()
	conflictLane := lanes[1] // prep

	// Pre-crear una cola con argumentos incompatibles.
	adminCh, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = adminCh.Close() }()

	_, err = adminCh.QueueDeclare(
		conflictLane.Queue,
		true,
		false,
		false,
		false,
		amqp.Table{"x-max-priority": 5},
	)
	require.NoError(t, err)

	conn, err := Connect(connectionString)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	ensureErr := conn.EnsureLanes(lanes)
	require.Error(t, ensureErr)
	assert.Contains(t, ensureErr.Error(), conflictLane.Queue)

	// El canal de publicar debe seguir abierto.
	assert.False(t, conn.GetChannel().IsClosed(), "el canal de publicar no debe cerrarse por conflicto en una cola")

	// Las otras tres colas deben quedar creadas.
	for _, lane := range lanes {
		if lane.Name == conflictLane.Name {
			continue
		}
		_, exists := queueExistsPassive(t, container, lane.Queue)
		assert.True(t, exists, "la cola sana %s debe haberse creado", lane.Queue)
	}

	// El canal de publicar sigue entregando mensajes en una cola sana.
	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	healthyLane := lanes[3] // section_text
	want := laneProbePayload{Lane: healthyLane.Name, Seq: 42}
	require.NoError(t, pub.Publish(context.Background(), healthyLane.Exchange, healthyLane.RoutingKey, want))

	waitForQueueMessages(t, container, healthyLane.Queue, 1, laneTestTimeout)
	consumeExactPayload(t, container, healthyLane.Queue, want)
}

func TestEnsureLanes_ReconnectRestoresDeletedQueueBeforeFirstPublish(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	proxy, proxyURL := newAMQPTCPProxy(t, connectionString)
	conn, err := ConnectWithReconnect(proxyURL, ReconnectConfig{
		Enabled:      true,
		InitialDelay: 50 * time.Millisecond,
		MaxDelay:     200 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	lanes := EduGoLanes()
	target := lanes[3] // section_text
	require.NoError(t, conn.EnsureLanes(lanes))

	// Borrar la cola antes del corte de conexion.
	deleteQueueIfExists(t, container, target.Queue)
	_, exists := queueExistsPassive(t, container, target.Queue)
	require.False(t, exists, "la cola debe estar borrada antes de reconectar")

	// Cortar la conexion TCP real y esperar la senal de reconexion.
	proxy.DropActive()
	select {
	case <-conn.NotifyReconnect():
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando reconexion")
	}

	// La cola ya debe existir ANTES de la primera publicacion tras reconectar.
	_, exists = queueExistsPassive(t, container, target.Queue)
	require.True(t, exists, "la cola debe haberse redeclarado antes de poner en uso la conexion nueva")

	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	want := laneProbePayload{Lane: target.Name, Seq: 7}
	require.NoError(t, pub.Publish(context.Background(), target.Exchange, target.RoutingKey, want))

	waitForQueueMessages(t, container, target.Queue, 1, laneTestTimeout)
	consumeExactPayload(t, container, target.Queue, want)
}

func TestEnsureLanes_ListUpdatedDuringReconnectIsDeclared(t *testing.T) {
	container, connectionString := setupRabbitContainer(t)
	cleanupEduGoLanes(t, container)
	t.Cleanup(func() { cleanupEduGoLanes(t, container) })

	proxy, proxyURL := newAMQPTCPProxy(t, connectionString)
	conn, err := ConnectWithReconnect(proxyURL, ReconnectConfig{
		Enabled:      true,
		InitialDelay: 50 * time.Millisecond,
		MaxDelay:     200 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	allLanes := EduGoLanes()
	require.NoError(t, conn.EnsureLanes(allLanes[:1]))

	// Simular la ventana exacta: tras copiar la lista vieja en tryReconnect y antes de
	// instalar la conexion nueva, otro goroutine llama a EnsureLanes con la lista ampliada.
	var updatedOnce sync.Once
	var updateErr error
	conn.onReconnectLanesSnapshot = func() {
		updatedOnce.Do(func() {
			updateErr = conn.EnsureLanes(allLanes)
		})
	}

	proxy.DropActive()
	select {
	case <-conn.NotifyReconnect():
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando reconexion")
	}

	// Durante el corte la conexion vieja esta cerrada, por lo que EnsureLanes puede devolver error,
	// pero debe haber guardado la lista ampliada y tryReconnect debe haberla declarado.
	if updateErr != nil && !errors.Is(updateErr, amqp.ErrClosed) {
		t.Logf("EnsureLanes durante reconexion devolvio error esperado por conexion cerrada: %v", updateErr)
	}

	addedLane := allLanes[3] // section_text
	_, exists := queueExistsPassive(t, container, addedLane.Queue)
	require.True(t, exists, "la cola registrada mientras se reconectaba debe estar declarada al reconectar")

	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	want := laneProbePayload{Lane: addedLane.Name, Seq: 99}
	require.NoError(t, pub.Publish(context.Background(), addedLane.Exchange, addedLane.RoutingKey, want))

	waitForQueueMessages(t, container, addedLane.Queue, 1, laneTestTimeout)
	consumeExactPayload(t, container, addedLane.Queue, want)
}
