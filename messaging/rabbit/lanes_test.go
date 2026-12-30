package rabbit

import (
	"context"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEduGoLanes_ExactDefinition(t *testing.T) {
	expected := []Lane{
		{
			Name:               "review",
			Exchange:           "edugo.assessments",
			RoutingKey:         "attempt.review_requested",
			Queue:              "edugo.attempt.review_requested",
			DeadLetterExchange: "edugo_dlx",
			DeadLetterQueue:    "edugo.attempt.review_requested.dlq",
		},
		{
			Name:               "prep",
			Exchange:           "edugo.assessments",
			RoutingKey:         "question.prep_requested",
			Queue:              "edugo.question.prep_requested",
			DeadLetterExchange: "edugo_dlx",
			DeadLetterQueue:    "edugo.question.prep_requested.dlq",
		},
		{
			Name:               "material",
			Exchange:           "edugo.materials",
			RoutingKey:         "material.assessment_requested",
			Queue:              "edugo.material.assessment.requested",
			DeadLetterExchange: "edugo_dlx",
			DeadLetterQueue:    "edugo.material.assessment.requested.dlq",
		},
		{
			Name:               "section_text",
			Exchange:           "edugo.materials",
			RoutingKey:         "section.text_requested",
			Queue:              "edugo.section.text_requested",
			DeadLetterExchange: "edugo_dlx",
			DeadLetterQueue:    "edugo.section.text_requested.dlq",
		},
	}

	got := EduGoLanes()
	require.Equal(t, expected, got)
}

func TestEduGoLanes_ReturnsFreshCopy(t *testing.T) {
	first := EduGoLanes()
	require.Len(t, first, 4)

	first[0].Name = "mutated"
	first[0].Queue = "mutated.queue"
	first[0].Exchange = "mutated.exchange"

	second := EduGoLanes()
	require.Len(t, second, 4)
	assert.Equal(t, "review", second[0].Name)
	assert.Equal(t, "edugo.attempt.review_requested", second[0].Queue)
	assert.Equal(t, "edugo.assessments", second[0].Exchange)
}

func TestEnsureLanes_ClosedConnectionReturnsErrorWithoutPanic(t *testing.T) {
	t.Run("nil connection", func(t *testing.T) {
		var conn *Connection
		err := conn.EnsureLanes(EduGoLanes())
		require.Error(t, err)
	})

	t.Run("closed connection", func(t *testing.T) {
		conn := &Connection{
			closeCh: make(chan struct{}),
		}
		lanes := EduGoLanes()
		err := conn.EnsureLanes(lanes)
		require.Error(t, err)
		assert.Equal(t, lanes, conn.lanes, "debe recordar la lista incluso cuando la conexion esta cerrada")
	})
}

func TestPublisherRepair_CloseDuringRepair_DoesNotInstallChannel(t *testing.T) {
	closedCh := &fakePublishChannel{closed: true, publishErr: amqp.ErrClosed}
	repairedCh := &fakePublishChannel{}

	var h *repairTestHarness
	h = newRepairTestHarness(true, closedCh, &channelRepairOps{
		isConnClosed:   func() bool { return false },
		redeclareLanes: func([]Lane) error { return nil },
		openChannel: func() (publishChannel, error) {
			// Alguien cierra la conexion mientras se abre el canal nuevo.
			return repairedCh, h.conn.Close()
		},
		exchangeExists: func(string) error { return nil },
	})

	err := h.pub.Publish(context.Background(), "edugo.materials", "section.text_requested", map[string]string{"id": "closing"})
	require.ErrorIs(t, err, amqp.ErrClosed)

	calls, _ := repairedCh.stats()
	assert.Equal(t, 0, calls, "tras Close() no se envia nada")
	assert.True(t, repairedCh.IsClosed(), "el canal nuevo no debe quedar abierto")
	assert.Same(t, closedCh, h.conn.currentPublishChannel(), "el canal nuevo no debe quedar en uso")
}
