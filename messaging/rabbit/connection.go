package rabbit

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// publishChannel abstrae el canal de publicacion para permitir dobles en pruebas sin Docker.
type publishChannel interface {
	PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error
	IsClosed() bool
	Close() error
}

// channelRepairOps permite sustituir las operaciones de broker en pruebas unitarias de reparacion.
type channelRepairOps struct {
	isConnClosed   func() bool
	redeclareLanes func(lanes []Lane) error
	openChannel    func() (publishChannel, error)
	exchangeExists func(exchange string) error
}

// Connection encapsula la conexion a RabbitMQ
type Connection struct {
	conn         *amqp.Connection
	channel      publishChannel
	url          string
	mu           sync.RWMutex
	topoMu       sync.Mutex // orden estricto: topoMu antes que mu; mu nunca se retiene en I/O
	reconnectCfg ReconnectConfig
	closeCh      chan struct{}
	closeOnce    sync.Once
	loopDone     chan struct{}
	reconnectCh  chan struct{}
	logger       func(msg string, args ...any)
	lanes        []Lane
	repairOps    *channelRepairOps
}

// Connect establece una conexion a RabbitMQ
func Connect(url string) (*Connection, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}

	channel, err := conn.Channel()
	if err != nil {
		_ = conn.Close() //nolint:errcheck // Ignorar error en cleanup, el error principal es el de channel
		return nil, fmt.Errorf("failed to open channel: %w", err)
	}

	return &Connection{
		conn:    conn,
		channel: channel,
		url:     url,
		closeCh: make(chan struct{}),
	}, nil
}

// ConnectWithReconnect establece una conexion con reconexion automatica al desconectarse.
func ConnectWithReconnect(url string, cfg ReconnectConfig) (*Connection, error) {
	c, err := Connect(url)
	if err != nil {
		return nil, err
	}
	c.reconnectCfg = cfg
	c.reconnectCh = make(chan struct{}, 1)

	if cfg.Enabled {
		c.loopDone = make(chan struct{})
		go c.reconnectLoop()
	}

	return c, nil
}

// reconnectLoop observa notificaciones de cierre de conexion y dispara la reconexion.
func (c *Connection) reconnectLoop() {
	if c.loopDone != nil {
		defer close(c.loopDone)
	}
	for {
		if c.isShuttingDown() {
			return
		}

		c.mu.RLock()
		conn := c.conn
		c.mu.RUnlock()

		if conn == nil || conn.IsClosed() {
			// La conexion no esta disponible, intentar reconectar
			if !c.doReconnect() {
				if !c.isShuttingDown() {
					c.log("reconnect loop saliendo: intentos maximos agotados")
				}
				return
			}
			continue
		}

		amqpErr, shouldReconnect := c.waitForConnClose(conn)
		if !shouldReconnect {
			return
		}
		c.log("conexion RabbitMQ perdida, reconectando...", "error", amqpErr)
		if !c.doReconnect() {
			if !c.isShuttingDown() {
				c.log("reconnect loop saliendo: intentos maximos agotados")
			}
			return
		}
	}
}

// waitForConnClose espera hasta que se cierre la conexion observada o se pida Close().
// Solo devuelve shouldReconnect=false cuando alguien llamo a Close(); si NotifyClose cierra
// sin error (!ok) con Close() sin llamar, la conexion pudo caer antes de registrar el aviso.
func (c *Connection) waitForConnClose(conn *amqp.Connection) (*amqp.Error, bool) {
	notifyClose := make(chan *amqp.Error, 1)
	conn.NotifyClose(notifyClose)

	select {
	case <-c.closeCh:
		return nil, false
	case amqpErr, ok := <-notifyClose:
		if c.isShuttingDown() {
			return nil, false
		}
		if !ok {
			// Nunca un *amqp.Error nil: un logger que llame a Error() entraria en panico.
			return amqp.ErrClosed, true
		}
		return amqpErr, true
	}
}

// doReconnect intenta restablecer la conexion con backoff exponencial.
// Retorna true si la reconexion fue exitosa, false si se agotaron los intentos o se cerro.
func (c *Connection) doReconnect() bool {
	delay := c.reconnectCfg.InitialDelay
	if delay == 0 {
		delay = time.Second
	}
	maxDelay := c.reconnectCfg.MaxDelay
	if maxDelay == 0 {
		maxDelay = 30 * time.Second
	}

	for attempt := 1; c.reconnectCfg.MaxAttempts == 0 || attempt <= c.reconnectCfg.MaxAttempts; attempt++ {
		select {
		case <-c.closeCh:
			return false
		case <-time.After(delay):
		}

		if c.tryReconnect(attempt) {
			return true
		}

		delay = nextBackoff(delay, maxDelay)
	}

	c.log("reconexion RabbitMQ fallida tras intentos maximos", "max_attempts", c.reconnectCfg.MaxAttempts)
	return false
}

// tryReconnect intenta una reconexion individual. Retorna true si fue exitosa.
func (c *Connection) tryReconnect(attempt int) bool {
	conn, err := amqp.Dial(c.url)
	if err != nil {
		c.log("reconexion RabbitMQ fallida", "attempt", attempt, "error", err)
		return false
	}

	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close() //nolint:errcheck // cleanup en error de canal
		c.log("creacion de canal fallida tras reconexion", "attempt", attempt, "error", err)
		return false
	}

	c.topoMu.Lock()
	if c.isShuttingDown() {
		c.topoMu.Unlock()
		_ = ch.Close()   //nolint:errcheck // cleanup de recursos huerfanos
		_ = conn.Close() //nolint:errcheck // cleanup de recursos huerfanos
		return false
	}

	c.mu.RLock()
	lanes := slices.Clone(c.lanes)
	c.mu.RUnlock()

	// Declarar topologia sobre la conexion nueva antes de ponerla en uso; un fallo se anota y no frena.
	if len(lanes) > 0 {
		if err := declareLanesOnConn(conn, lanes); err != nil {
			c.log("error al redeclarar colas tras reconexion RabbitMQ", "error", err)
		}
	}

	// Revalidar closeCh dentro de mu para no instalar recursos tras Close().
	c.mu.Lock()
	if c.isShuttingDown() {
		c.mu.Unlock()
		c.topoMu.Unlock()
		_ = ch.Close()   //nolint:errcheck // cleanup de recursos huerfanos
		_ = conn.Close() //nolint:errcheck // cleanup de recursos huerfanos
		return false
	}
	c.conn = conn
	c.channel = ch
	c.mu.Unlock()
	c.topoMu.Unlock()

	c.log("RabbitMQ reconectado exitosamente", "attempt", attempt)

	// Notificar a los listeners
	select {
	case c.reconnectCh <- struct{}{}:
	default:
	}

	return true
}

// log escribe un mensaje de log si el logger esta configurado.
// Accede a c.logger bajo RLock para evitar data race con SetLogger.
func (c *Connection) log(msg string, args ...any) {
	c.mu.RLock()
	lgr := c.logger
	c.mu.RUnlock()

	if lgr != nil {
		lgr(msg, args...)
	}
}

// nextBackoff duplica el delay hasta maxDelay.
func nextBackoff(delay, maxDelay time.Duration) time.Duration {
	delay *= 2
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

// NotifyReconnect retorna un canal que recibe una senal cuando la conexion se restablece.
// Retorna nil si la reconexion no esta habilitada.
func (c *Connection) NotifyReconnect() <-chan struct{} {
	return c.reconnectCh
}

// SetLogger configura un logger opcional para eventos de reconexion.
// Es seguro para uso concurrente.
func (c *Connection) SetLogger(logger func(msg string, args ...any)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logger = logger
}

// GetChannel retorna el canal de RabbitMQ de forma segura para concurrencia.
func (c *Connection) GetChannel() *amqp.Channel {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if ch, ok := c.channel.(*amqp.Channel); ok {
		return ch
	}
	return nil
}

func (c *Connection) currentPublishChannel() publishChannel {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.channel
}

func (c *Connection) isShuttingDown() bool {
	if c.closeCh == nil {
		return false
	}
	select {
	case <-c.closeCh:
		return true
	default:
		return false
	}
}

func (c *Connection) canRepairChannel() bool {
	return c != nil && c.reconnectCfg.Enabled
}

func (c *Connection) isConnClosedForRepair() bool {
	if c == nil {
		return true
	}
	if c.repairOps != nil {
		return c.repairOps.isConnClosed()
	}
	return c.IsClosed()
}

// repairPublishChannel redeclara los carriles, reabre el canal de publicacion si sigue cerrado
// y comprueba que el intercambio destino exista sin tocar el canal recien abierto.
func (c *Connection) repairPublishChannel(failed publishChannel, exchange, routingKey string) (publishChannel, error) {
	c.topoMu.Lock()
	defer c.topoMu.Unlock()

	if c.isShuttingDown() || c.isConnClosedForRepair() {
		return nil, amqp.ErrClosed
	}

	c.mu.RLock()
	conn := c.conn
	curCh := c.channel
	lanes := slices.Clone(c.lanes)
	c.mu.RUnlock()

	// Solo una goroutine redeclara y reabre cuando varias encuentran el mismo canal cerrado.
	if curCh == failed || curCh == nil || curCh.IsClosed() {
		if len(lanes) > 0 {
			if err := c.redeclareLanesForRepair(conn, lanes); err != nil {
				c.log("error al redeclarar colas durante reparacion de canal RabbitMQ", "error", err)
			}
		}

		newCh, err := c.openChannelForRepair(conn)
		if err != nil {
			c.log("no se pudo reabrir canal RabbitMQ", "exchange", exchange, "routing_key", routingKey, "error", err)
			return nil, err
		}

		c.mu.Lock()
		if c.isShuttingDown() {
			c.mu.Unlock()
			_ = newCh.Close() //nolint:errcheck // cleanup si Close() corrio durante la reparacion
			return nil, amqp.ErrClosed
		}
		c.channel = newCh
		curCh = newCh
		c.mu.Unlock()

		c.log("canal RabbitMQ reabierto", "exchange", exchange, "routing_key", routingKey)
	}

	if exchange != "" {
		if err := c.checkExchangeForRepair(conn, exchange); err != nil {
			c.log("intercambio RabbitMQ no existe tras reabrir canal", "exchange", exchange, "routing_key", routingKey, "error", err)
			return nil, err
		}
	}

	return curCh, nil
}

func (c *Connection) redeclareLanesForRepair(conn *amqp.Connection, lanes []Lane) error {
	if c.repairOps != nil {
		return c.repairOps.redeclareLanes(lanes)
	}
	return declareLanesOnConn(conn, lanes)
}

func (c *Connection) openChannelForRepair(conn *amqp.Connection) (publishChannel, error) {
	if c.repairOps != nil {
		return c.repairOps.openChannel()
	}
	return conn.Channel()
}

func (c *Connection) checkExchangeForRepair(conn *amqp.Connection, exchange string) error {
	if c.repairOps != nil {
		return c.repairOps.exchangeExists(exchange)
	}
	return checkExchangeExists(conn, exchange)
}

// checkExchangeExists valida en un canal temporal para que un 404 no cierre el canal de publicacion.
func checkExchangeExists(conn *amqp.Connection, exchange string) error {
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }() //nolint:errcheck // cierre de canal temporal de comprobacion
	return ch.ExchangeDeclarePassive(exchange, "topic", true, false, false, false, nil)
}

// GetConnection retorna la conexion de RabbitMQ de forma segura para concurrencia.
func (c *Connection) GetConnection() *amqp.Connection {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.conn
}

// Close cierra la conexion y el canal
func (c *Connection) Close() error {
	if c.closeCh != nil {
		c.closeOnce.Do(func() {
			close(c.closeCh)
		})
	}

	c.mu.RLock()
	ch := c.channel
	conn := c.conn
	c.mu.RUnlock()

	var errs []error
	if ch != nil {
		if err := ch.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close channel: %w", err))
		}
	}
	if conn != nil {
		if err := conn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close connection: %w", err))
		}
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// IsClosed verifica si la conexion esta cerrada
func (c *Connection) IsClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.conn == nil || c.conn.IsClosed()
}

// DeclareExchange declara un exchange
func (c *Connection) DeclareExchange(cfg ExchangeConfig) error {
	ch := c.GetChannel()
	if ch == nil {
		return fmt.Errorf("channel is nil")
	}
	return ch.ExchangeDeclare(
		cfg.Name,
		cfg.Type,
		cfg.Durable,
		cfg.AutoDelete,
		false, // internal
		false, // no-wait
		nil,   // arguments
	)
}

// DeclareQueue declara una cola
func (c *Connection) DeclareQueue(cfg QueueConfig) (amqp.Queue, error) {
	ch := c.GetChannel()
	if ch == nil {
		return amqp.Queue{}, fmt.Errorf("channel is nil")
	}
	return ch.QueueDeclare(
		cfg.Name,
		cfg.Durable,
		cfg.AutoDelete,
		cfg.Exclusive,
		false, // no-wait
		cfg.Args,
	)
}

// BindQueue vincula una cola a un exchange con una routing key
func (c *Connection) BindQueue(queueName, routingKey, exchangeName string) error {
	ch := c.GetChannel()
	if ch == nil {
		return fmt.Errorf("channel is nil")
	}
	return ch.QueueBind(
		queueName,
		routingKey,
		exchangeName,
		false, // no-wait
		nil,   // arguments
	)
}

// SetPrefetchCount establece el prefetch count
func (c *Connection) SetPrefetchCount(count int) error {
	ch := c.GetChannel()
	if ch == nil {
		return fmt.Errorf("channel is nil")
	}
	return ch.Qos(
		count, // prefetch count
		0,     // prefetch size
		false, // global
	)
}

// HealthCheck verifica si la conexion esta activa
// Crea un canal temporal para evitar race conditions cuando se llama concurrentemente
func (c *Connection) HealthCheck() error {
	if c.IsClosed() {
		return fmt.Errorf("connection is closed")
	}

	// Obtener conexion bajo RLock
	conn := c.GetConnection()
	if conn == nil {
		return fmt.Errorf("connection is closed")
	}

	// Crear un canal temporal para este health check
	// Esto evita race conditions cuando multiples goroutines llaman HealthCheck concurrentemente
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	defer func() { _ = ch.Close() }() //nolint:errcheck // Health check cleanup

	// Intentar declarar un exchange temporal para verificar conectividad
	tempExchange := fmt.Sprintf("health_check_%d", time.Now().UnixNano())
	err = ch.ExchangeDeclare(
		tempExchange,
		"fanout",
		false, // durable
		true,  // auto-delete
		false, // internal
		false, // no-wait
		nil,   // arguments
	)
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}

	// Eliminar el exchange temporal
	return ch.ExchangeDelete(tempExchange, false, false)
}
