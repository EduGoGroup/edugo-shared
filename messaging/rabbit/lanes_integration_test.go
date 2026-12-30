//go:build integration

//nolint:errcheck // Tests: errores de Close() en cleanup se ignoran intencionalmente
package rabbit

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestReconnectLoop_WaitForConnClose_ClosedConnReconnects(t *testing.T) {
	_, connectionString := setupRabbitContainer(t)

	proxy, proxyURL := newAMQPTCPProxy(t, connectionString)
	rawConn, err := amqp.Dial(proxyURL)
	require.NoError(t, err)
	proxy.waitNextAccepted(t)

	// Cortar TCP y esperar a que amqp091-go marque la conexion cerrada (noNotify=true)
	// antes de llamar a waitForConnClose: reproduce exactamente la carrera entre IsClosed y NotifyClose.
	rawClosed := rawConn.NotifyClose(make(chan *amqp.Error, 1))
	proxy.DropActive()
	select {
	case <-rawClosed:
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando cierre de la conexion AMQP")
	}
	require.True(t, rawConn.IsClosed())

	c := &Connection{closeCh: make(chan struct{})}
	closeErr, shouldReconnect := c.waitForConnClose(rawConn)
	require.NotNil(t, closeErr, "el error que se anota en el log no puede ser nil")
	assert.True(t, shouldReconnect, "con conexion ya cerrada al llamar a NotifyClose y sin Close(), debe reconectar")
}

func TestReconnectLoop_UnderlyingCloseWithoutClientCloseReconnects(t *testing.T) {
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

	lanes := EduGoLanes()
	target := lanes[3] // section_text
	require.NoError(t, conn.EnsureLanes(lanes))

	// Cerrar la conexion AMQP subyacente sin llamar a conn.Close() provoca !ok en NotifyClose.
	require.NoError(t, conn.GetConnection().Close())

	select {
	case <-conn.NotifyReconnect():
	case <-conn.loopDone:
		t.Fatal("reconnectLoop termino para siempre sin que nadie llamara a Close()")
	case <-time.After(laneTestTimeout):
		t.Fatal("timeout esperando reconexion tras cierre sin error de la conexion subyacente")
	}

	assert.False(t, conn.IsClosed())
	pub := NewPublisher(conn)
	defer func() { _ = pub.Close() }()

	want := laneProbePayload{Lane: target.Name, Seq: 101}
	require.NoError(t, pub.Publish(context.Background(), target.Exchange, target.RoutingKey, want))
	waitForAtLeastOneMessage(t, container, target.Queue)
	consumeExactPayload(t, container, target.Queue, want)
}

func TestReconnectLoop_CloseStopsLoopWithoutReconnecting(t *testing.T) {
	_, connectionString := setupRabbitContainer(t)

	t.Run("active connection", func(t *testing.T) {
		proxy, proxyURL := newAMQPTCPProxy(t, connectionString)
		conn, err := ConnectWithReconnect(proxyURL, ReconnectConfig{
			Enabled:      true,
			InitialDelay: 50 * time.Millisecond,
			MaxDelay:     200 * time.Millisecond,
		})
		require.NoError(t, err)
		proxy.waitNextAccepted(t)

		require.NoError(t, conn.Close())

		select {
		case <-conn.loopDone:
		case <-time.After(laneTestTimeout):
			t.Fatal("reconnectLoop siguio viva tras Close()")
		}

		assert.True(t, conn.IsClosed())
		select {
		case <-conn.NotifyReconnect():
			t.Fatal("no debe reconectar despues de Close()")
		default:
		}
		select {
		case <-proxy.acceptedCh:
			t.Fatal("el proxy no debe recibir ninguna reconexion despues de Close()")
		default:
		}
	})

	t.Run("during reconnect backoff", func(t *testing.T) {
		proxy, proxyURL := newAMQPTCPProxy(t, connectionString)
		conn, err := ConnectWithReconnect(proxyURL, ReconnectConfig{
			Enabled:      true,
			InitialDelay: 5 * time.Second,
			MaxDelay:     10 * time.Second,
		})
		require.NoError(t, err)
		proxy.waitNextAccepted(t)

		proxy.DropActive()
		require.Eventually(t, conn.IsClosed, laneTestTimeout, 10*time.Millisecond)

		start := time.Now()
		if closeErr := conn.Close(); closeErr != nil {
			require.ErrorIs(t, closeErr, amqp.ErrClosed)
		}

		select {
		case <-conn.loopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("reconnectLoop no salio al llamar a Close() durante el backoff")
		}
		assert.Less(t, time.Since(start), 2*time.Second)

		select {
		case <-proxy.acceptedCh:
			t.Fatal("no debe reconectar tras Close() durante el backoff")
		default:
		}
	})

	t.Run("waitForConnClose after Close returns false", func(t *testing.T) {
		rawConn, err := amqp.Dial(connectionString)
		require.NoError(t, err)
		require.NoError(t, rawConn.Close())

		c := &Connection{closeCh: make(chan struct{})}
		require.NoError(t, c.Close())

		_, shouldReconnect := c.waitForConnClose(rawConn)
		assert.False(t, shouldReconnect, "tras Close() waitForConnClose no debe pedir reconexion")
	})
}
