package rabbit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedPublish struct {
	exchange   string
	routingKey string
	body       []byte
}

type fakePublishChannel struct {
	mu           sync.Mutex
	closed       bool
	publishErr   error
	onPublish    func(ctx context.Context, exchange, key string, msg amqp.Publishing) error
	publishCalls int
	delivered    []recordedPublish
}

func (f *fakePublishChannel) PublishWithContext(
	ctx context.Context,
	exchange, key string,
	_, _ bool,
	msg amqp.Publishing,
) error {
	f.mu.Lock()
	f.publishCalls++
	fn := f.onPublish
	err := f.publishErr
	closed := f.closed
	f.mu.Unlock()

	if fn != nil {
		err = fn(ctx, exchange, key, msg)
	} else if err == nil && closed {
		err = amqp.ErrClosed
	}

	if err != nil {
		return err
	}

	f.mu.Lock()
	f.delivered = append(f.delivered, recordedPublish{
		exchange:   exchange,
		routingKey: key,
		body:       append([]byte(nil), msg.Body...),
	})
	f.mu.Unlock()
	return nil
}

func (f *fakePublishChannel) IsClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakePublishChannel) stats() (calls int, delivered []recordedPublish) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedPublish, len(f.delivered))
	copy(out, f.delivered)
	return f.publishCalls, out
}

type logEntry struct {
	msg  string
	args []any
}

type repairTestHarness struct {
	conn           *Connection
	pub            Publisher
	redeclareCalls atomic.Int32
	openCalls      atomic.Int32
	checkCalls     atomic.Int32
	logsMu         sync.Mutex
	logs           []logEntry
}

func newRepairTestHarness(
	reconnectEnabled bool,
	initialCh amqpChannel,
	ops *channelRepairOps,
) *repairTestHarness {
	h := &repairTestHarness{}
	conn := &Connection{
		reconnectCfg: ReconnectConfig{Enabled: reconnectEnabled},
		closeCh:      make(chan struct{}),
		lanes:        EduGoLanes(),
		pubCh:        initialCh,
		repairOps:    ops,
	}
	conn.SetLogger(func(msg string, args ...any) {
		h.logsMu.Lock()
		h.logs = append(h.logs, logEntry{msg: msg, args: append([]any(nil), args...)})
		h.logsMu.Unlock()
	})
	h.conn = conn
	h.pub = NewPublisher(conn)
	return h
}

func (h *repairTestHarness) snapshotLogs() []logEntry {
	h.logsMu.Lock()
	defer h.logsMu.Unlock()
	out := make([]logEntry, len(h.logs))
	copy(out, h.logs)
	return out
}

func TestPublisherRepair_ClosedChannelAliveConn_RepairsOnceAndDeliversOnce(t *testing.T) {
	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}
	repairedCh := &fakePublishChannel{}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			return repairedCh, nil
		},
		exchangeExists: func(ex string) error {
			h.checkCalls.Add(1)
			assert.Equal(t, "edugo.materials", ex)
			return nil
		},
	})

	payload := map[string]string{"id": "msg-1"}
	err := h.pub.Publish(context.Background(), "edugo.materials", "section.text_requested", payload)
	require.NoError(t, err)

	assert.Equal(t, int32(1), h.redeclareCalls.Load())
	assert.Equal(t, int32(1), h.openCalls.Load())
	assert.Equal(t, int32(1), h.checkCalls.Load())

	oldCalls, oldDelivered := closedCh.stats()
	assert.Equal(t, 1, oldCalls)
	assert.Empty(t, oldDelivered)

	newCalls, newDelivered := repairedCh.stats()
	assert.Equal(t, 1, newCalls)
	require.Len(t, newDelivered, 1)
	assert.Equal(t, "edugo.materials", newDelivered[0].exchange)
	assert.Equal(t, "section.text_requested", newDelivered[0].routingKey)

	var decoded map[string]string
	require.NoError(t, json.Unmarshal(newDelivered[0].body, &decoded))
	assert.Equal(t, payload, decoded)

	logs := h.snapshotLogs()
	require.NotEmpty(t, logs)
	assert.Contains(t, logs[0].msg, "canal RabbitMQ reabierto")
}

func TestPublisherRepair_RetryFails_TwoAttemptsMaxAndContractError(t *testing.T) {
	retryCause := errors.New("broker reset on retry")
	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}
	repairedCh := &fakePublishChannel{publishErr: retryCause}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			return repairedCh, nil
		},
		exchangeExists: func(_ string) error {
			h.checkCalls.Add(1)
			return nil
		},
	})

	err := h.pub.Publish(context.Background(), "edugo.materials", "section.text_requested", map[string]string{"id": "msg-2"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish message")
	assert.Contains(t, err.Error(), retryCause.Error())
	assert.ErrorIs(t, err, amqp.ErrClosed)

	assert.Equal(t, int32(1), h.openCalls.Load())
	oldCalls, _ := closedCh.stats()
	newCalls, newDelivered := repairedCh.stats()
	assert.Equal(t, 1, oldCalls)
	assert.Equal(t, 1, newCalls)
	assert.Empty(t, newDelivered)
}

func TestPublisherRepair_MissingExchangeAfterRepair_NoSecondPublish(t *testing.T) {
	missingErr := &amqp.Error{Code: 404, Reason: "NOT_FOUND - no exchange 'missing.ex'"}
	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}
	repairedCh := &fakePublishChannel{}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			return repairedCh, nil
		},
		exchangeExists: func(_ string) error {
			h.checkCalls.Add(1)
			return missingErr
		},
	})

	err := h.pub.Publish(context.Background(), "missing.ex", "rk", map[string]string{"id": "msg-3"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish message")
	assert.Contains(t, err.Error(), "NOT_FOUND")
	assert.ErrorIs(t, err, amqp.ErrClosed)

	oldCalls, _ := closedCh.stats()
	newCalls, newDelivered := repairedCh.stats()
	assert.Equal(t, 1, oldCalls)
	assert.Equal(t, 0, newCalls, "no debe haber segundo envio si falta el exchange")
	assert.Empty(t, newDelivered)

	// Debe haberse anotado tanto la reapertura del canal como el fallo por exchange ausente.
	logs := h.snapshotLogs()
	var sawReopen, sawFailure bool
	for _, entry := range logs {
		if entry.msg == "canal RabbitMQ reabierto" {
			sawReopen = true
		}
		if entry.msg != "canal RabbitMQ reabierto" {
			sawFailure = true
		}
	}
	assert.True(t, sawReopen, "debe anotar 'canal RabbitMQ reabierto' al instalar el canal nuevo")
	assert.True(t, sawFailure, "debe anotar tambien el fallo de exchange ausente")
}

func TestPublisherRepair_OpenChannelFails_NoSecondPublish(t *testing.T) {
	openErr := errors.New("channel max reached")
	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			return nil, openErr
		},
		exchangeExists: func(_ string) error {
			h.checkCalls.Add(1)
			return nil
		},
	})

	err := h.pub.Publish(context.Background(), "edugo.materials", "section.text_requested", map[string]string{"id": "msg-open-fail"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish message")
	assert.Contains(t, err.Error(), openErr.Error())
	assert.ErrorIs(t, err, amqp.ErrClosed)

	calls, delivered := closedCh.stats()
	assert.Equal(t, 1, calls)
	assert.Empty(t, delivered)
	assert.Equal(t, int32(0), h.checkCalls.Load())
	assert.NotEmpty(t, h.snapshotLogs())
}

func TestPublisherRepair_NoRepairOnConnClosedCtxOtherErrorOrDisabled(t *testing.T) {
	tests := []struct {
		name             string
		reconnectEnabled bool
		connClosed       bool
		cancelCtx        bool
		publishErr       error
		wantPubCalls     int
	}{
		{
			name:             "connection closed",
			reconnectEnabled: true,
			connClosed:       true,
			publishErr:       amqp.ErrClosed,
			wantPubCalls:     1,
		},
		{
			name:             "ctx expired before publish",
			reconnectEnabled: true,
			connClosed:       false,
			cancelCtx:        true,
			publishErr:       amqp.ErrClosed,
			wantPubCalls:     0,
		},
		{
			name:             "other non-ErrClosed error",
			reconnectEnabled: true,
			connClosed:       false,
			publishErr:       errors.New("temporary write error"),
			wantPubCalls:     1,
		},
		{
			name:             "reconnect disabled",
			reconnectEnabled: false,
			connClosed:       false,
			publishErr:       amqp.ErrClosed,
			wantPubCalls:     1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := &fakePublishChannel{closed: errors.Is(tc.publishErr, amqp.ErrClosed), publishErr: tc.publishErr}
			var h *repairTestHarness
			h = newRepairTestHarness(tc.reconnectEnabled, ch, &channelRepairOps{
				isConnClosed: func() bool { return tc.connClosed },
				redeclareLanes: func(_ []Lane) error {
					h.redeclareCalls.Add(1)
					return nil
				},
				openChannel: func() (amqpChannel, error) {
					h.openCalls.Add(1)
					return &fakePublishChannel{}, nil
				},
				exchangeExists: func(_ string) error {
					h.checkCalls.Add(1)
					return nil
				},
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelCtx {
				cancel()
			}

			err := h.pub.Publish(ctx, "edugo.materials", "section.text_requested", map[string]string{"case": tc.name})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to publish message")

			calls, delivered := ch.stats()
			assert.Equal(t, tc.wantPubCalls, calls)
			assert.Empty(t, delivered)
			assert.Equal(t, int32(0), h.redeclareCalls.Load())
			assert.Equal(t, int32(0), h.openCalls.Load())
		})
	}
}

func TestPublisherRepair_NilPublishIsNeverRepeated(t *testing.T) {
	ch := &fakePublishChannel{}
	ch.onPublish = func(_ context.Context, _, _ string, _ amqp.Publishing) error {
		// Simula cierre asincrono del canal justo despues de un envio que devolvio nil.
		ch.mu.Lock()
		ch.closed = true
		ch.mu.Unlock()
		return nil
	}

	var h *repairTestHarness
	h = newRepairTestHarness(true, ch, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			return &fakePublishChannel{}, nil
		},
		exchangeExists: func(_ string) error {
			h.checkCalls.Add(1)
			return nil
		},
	})

	err := h.pub.Publish(context.Background(), "edugo.materials", "section.text_requested", map[string]string{"id": "once"})
	require.NoError(t, err)

	calls, delivered := ch.stats()
	assert.Equal(t, 1, calls)
	require.Len(t, delivered, 1)
	assert.Equal(t, int32(0), h.redeclareCalls.Load())
	assert.Equal(t, int32(0), h.openCalls.Load())
}

func TestPublisherRepair_CtxExpiresDuringRepair_NoSecondPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}
	repairedCh := &fakePublishChannel{}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			// El contexto vence mientras se repara el canal.
			cancel()
			return repairedCh, nil
		},
		exchangeExists: func(_ string) error {
			h.checkCalls.Add(1)
			return nil
		},
	})

	err := h.pub.Publish(ctx, "edugo.materials", "section.text_requested", map[string]string{"id": "expired"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish message")
	assert.ErrorIs(t, err, context.Canceled)

	oldCalls, _ := closedCh.stats()
	newCalls, newDelivered := repairedCh.stats()
	assert.Equal(t, 1, oldCalls)
	assert.Equal(t, 0, newCalls, "si ctx vencio durante la reparacion no debe haber segundo envio")
	assert.Empty(t, newDelivered)
}

func TestPublisherRepair_ConcurrentClosedChannel_SingleRepairUnderRace(t *testing.T) {
	const workers = 8

	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}
	repairedCh := &fakePublishChannel{}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed: func() bool { return false },
		redeclareLanes: func(_ []Lane) error {
			h.redeclareCalls.Add(1)
			return nil
		},
		openChannel: func() (amqpChannel, error) {
			h.openCalls.Add(1)
			return repairedCh, nil
		},
		exchangeExists: func(_ string) error {
			h.checkCalls.Add(1)
			return nil
		},
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = h.pub.Publish(
				context.Background(),
				"edugo.materials",
				"section.text_requested",
				map[string]string{"worker": fmt.Sprintf("w-%d", idx)},
			)
		}(i)
	}

	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "goroutine %d fallo", i)
	}

	assert.Equal(t, int32(1), h.redeclareCalls.Load(), "solo una goroutine debe redeclarar")
	assert.Equal(t, int32(1), h.openCalls.Load(), "solo una goroutine debe reabrir el canal")

	_, delivered := repairedCh.stats()
	require.Len(t, delivered, workers)

	seen := make(map[string]int, workers)
	for _, msg := range delivered {
		assert.Equal(t, "edugo.materials", msg.exchange)
		assert.Equal(t, "section.text_requested", msg.routingKey)
		var decoded map[string]string
		require.NoError(t, json.Unmarshal(msg.body, &decoded))
		seen[decoded["worker"]]++
	}

	for i := range workers {
		key := fmt.Sprintf("w-%d", i)
		assert.Equal(t, 1, seen[key], "mensaje %s debe llegar exactamente una vez", key)
	}
}
