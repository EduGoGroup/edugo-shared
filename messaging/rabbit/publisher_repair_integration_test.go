//go:build integration

//nolint:errcheck // Tests: errores de Close() en cleanup se ignoran intencionalmente
package rabbit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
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
	Lane   string `json:"lane"`
	Seq    int    `json:"seq"`
	Marker string `json:"marker,omitempty"`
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

func waitForAtLeastOneMessage(t *testing.T, container *containers.RabbitMQContainer, queue string) {
	t.Helper()
	require.Eventually(t, func() bool {
		qInfo, ok := queueExistsPassive(t, container, queue)
		return ok && qInfo.Messages >= 1
	}, laneTestTimeout, 25*time.Millisecond, "timeout esperando al menos un mensaje en %s", queue)
}

// consumeExactPayload usa Basic.Get para leer el mensaje y comprobar con un segundo Get
// que no llego ningun duplicado a la cola.
func consumeExactPayload(t *testing.T, container *containers.RabbitMQContainer, queue string, expected laneProbePayload) {
	t.Helper()

	ch, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	msg, ok, err := ch.Get(queue, false)
	require.NoError(t, err)
	require.True(t, ok, "se esperaba un mensaje en cola %s", queue)

	var got laneProbePayload
	require.NoError(t, json.Unmarshal(msg.Body, &got))
	assert.Equal(t, expected, got, "payload distinto en cola %s", queue)
	require.NoError(t, msg.Ack(false))

	extra, hasExtra, err := ch.Get(queue, false)
	require.NoError(t, err)
	if hasExtra {
		_ = extra.Ack(false) //nolint:errcheck // limpiar duplicado antes de fallar
	}
	assert.False(t, hasExtra, "no debe haber mensaje duplicado en cola %s (extra: %s)", queue, string(extra.Body))
}

// amqpTCPProxy permite cortar conexiones TCP reales hacia el broker de prueba
// y observar cuándo entra una nueva conexión al reconectar.
type amqpTCPProxy struct {
	targetAddr string
	listener   net.Listener
	acceptedCh chan struct{}

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
	blockCh chan struct{}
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
		acceptedCh: make(chan struct{}, 16),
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

		p.mu.Lock()
		blockCh := p.blockCh
		p.mu.Unlock()
		if blockCh != nil {
			<-blockCh
		}

		upstreamConn, err := net.DialTimeout("tcp", p.targetAddr, 5*time.Second)
		if err != nil {
			_ = clientConn.Close()
			continue
		}

		p.track(clientConn, upstreamConn)
		select {
		case p.acceptedCh <- struct{}{}:
		default:
		}
		go p.pipe(clientConn, upstreamConn)
		go p.pipe(upstreamConn, clientConn)
	}
}

func (p *amqpTCPProxy) waitNextAccepted(t *testing.T) {
	t.Helper()
	select {
	case <-p.acceptedCh:
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando nueva conexion TCP en proxy")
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

func (p *amqpTCPProxy) pauseAccepts() func() {
	ch := make(chan struct{})
	p.mu.Lock()
	p.blockCh = ch
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.blockCh = nil
			p.mu.Unlock()
			close(ch)
		})
	}
}

func (p *amqpTCPProxy) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.listener.Close()
	p.DropActive()
}

func formatLogArgs(msg string, args ...any) string {
	var b strings.Builder
	b.WriteString(msg)
	for _, a := range args {
		b.WriteByte(' ')
		_, _ = fmt.Fprint(&b, a)
	}
	return b.String()
}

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
