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
		waitForAtLeastOneMessage(t, container, lane.Queue)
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

	waitForAtLeastOneMessage(t, container, healthyLane.Queue)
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
	proxy.waitNextAccepted(t) // drenar la conexion inicial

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

	waitForAtLeastOneMessage(t, container, target.Queue)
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
	proxy.waitNextAccepted(t) // drenar la conexion inicial

	allLanes := EduGoLanes()
	require.NoError(t, conn.EnsureLanes(allLanes[:1]))

	// Bloquear el candado de topologia para forzar contencion real entre tryReconnect y EnsureLanes.
	conn.topoMu.Lock()
	proxy.DropActive()
	// Esperar a que tryReconnect ya haya hecho Dial sobre el proxy y espere topoMu.
	proxy.waitNextAccepted(t)

	ensureDone := make(chan error, 1)
	go func() {
		ensureDone <- conn.EnsureLanes(allLanes)
	}()

	conn.topoMu.Unlock()

	select {
	case <-conn.NotifyReconnect():
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando reconexion")
	}

	select {
	case updateErr := <-ensureDone:
		if updateErr != nil {
			require.ErrorIs(t, updateErr, amqp.ErrClosed, "solo se admite ErrClosed cuando EnsureLanes corre durante el corte")
		}
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando fin de EnsureLanes")
	}

	addedLane := allLanes[3] // section_text
	_, exists := queueExistsPassive(t, container, addedLane.Queue)
	require.True(t, exists, "la cola registrada mientras se reconectaba debe estar declarada al terminar ambos")

	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	want := laneProbePayload{Lane: addedLane.Name, Seq: 99}
	require.NoError(t, pub.Publish(context.Background(), addedLane.Exchange, addedLane.RoutingKey, want))

	waitForAtLeastOneMessage(t, container, addedLane.Queue)
	consumeExactPayload(t, container, addedLane.Queue, want)
}

func TestEnsureLanes_ReconnectLogsDeclareFailureAndStillWorks(t *testing.T) {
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
	proxy.waitNextAccepted(t) // drenar la conexion inicial

	var logMu sync.Mutex
	var logs []string
	conn.SetLogger(func(msg string, args ...any) {
		logMu.Lock()
		logs = append(logs, formatLogArgs(msg, args...))
		logMu.Unlock()
	})

	lanes := EduGoLanes()
	conflictLane := lanes[1] // prep
	healthyLane := lanes[3]  // section_text
	require.NoError(t, conn.EnsureLanes(lanes))

	// Sustituir una cola por otra con opciones incompatibles y borrar un carril sano.
	deleteQueueIfExists(t, container, conflictLane.Queue)
	deleteQueueIfExists(t, container, healthyLane.Queue)

	adminCh, err := container.Channel()
	require.NoError(t, err)
	defer func() { _ = adminCh.Close() }()
	_, err = adminCh.QueueDeclare(conflictLane.Queue, true, false, false, false, amqp.Table{"x-max-priority": 5})
	require.NoError(t, err)

	proxy.DropActive()
	select {
	case <-conn.NotifyReconnect():
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando reconexion")
	}

	assert.False(t, conn.IsClosed(), "la conexion nueva debe quedar en uso aunque falle una declaracion")

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	assert.Contains(t, joined, conflictLane.Queue, "el log debe anotar la cola cuya declaracion fallo al reconectar")
	assert.NotContains(t, joined, proxyURL, "el log nunca debe incluir la direccion del broker")

	_, exists := queueExistsPassive(t, container, healthyLane.Queue)
	require.True(t, exists, "el carril sano debe quedar declarado tras reconectar")

	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	want := laneProbePayload{Lane: healthyLane.Name, Seq: 55}
	require.NoError(t, pub.Publish(context.Background(), healthyLane.Exchange, healthyLane.RoutingKey, want))

	waitForAtLeastOneMessage(t, container, healthyLane.Queue)
	consumeExactPayload(t, container, healthyLane.Queue, want)
}

func TestEnsureLanes_SavedWhileDisconnectedIsDeclaredOnReconnect(t *testing.T) {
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
	proxy.waitNextAccepted(t)

	allLanes := EduGoLanes()
	require.NoError(t, conn.EnsureLanes(allLanes[:1]))

	// Pausar reconexion mientras la conexion esta cerrada para garantizar que EnsureLanes
	// falle con ErrClosed pero conserve la lista ampliada para cuando reconecte.
	resume := proxy.pauseAccepts()
	defer resume()
	proxy.DropActive()
	require.Eventually(t, conn.IsClosed, laneTestTimeout, 10*time.Millisecond)

	err = conn.EnsureLanes(allLanes)
	require.ErrorIs(t, err, amqp.ErrClosed)

	resume()
	select {
	case <-conn.NotifyReconnect():
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando reconexion tras guardar lista en desconexion")
	}

	target := allLanes[3] // section_text
	_, exists := queueExistsPassive(t, container, target.Queue)
	require.True(t, exists, "la cola guardada mientras estaba desconectado debe declararse al reconectar")
}
