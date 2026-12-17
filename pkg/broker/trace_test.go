package broker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	broker2 "github.com/cago-frame/cago/pkg/broker/broker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// memBroker 把 Publish 的消息原样交给已订阅的 handler，用来观察 Header 是否携带了链路上下文
type memBroker struct {
	broker2.Broker
	published  *broker2.Message
	publishErr error
	handler    broker2.Handler
}

func (m *memBroker) Publish(_ context.Context, _ string, data *broker2.Message, _ ...broker2.PublishOption) error {
	m.published = data
	return m.publishErr
}

func (m *memBroker) Subscribe(_ context.Context, _ string, h broker2.Handler, _ ...broker2.SubscribeOption) (broker2.Subscriber, error) {
	m.handler = h
	return nil, nil
}

func (m *memBroker) String() string { return "mem" }

type memEvent struct {
	broker2.Event
	topic     string
	msg       *broker2.Message
	attempted int
}

func (e *memEvent) Topic() string               { return e.topic }
func (e *memEvent) Message() *broker2.Message   { return e.msg }
func (e *memEvent) Attempted() int              { return e.attempted }
func (e *memEvent) Requeue(time.Duration) error { return nil }

func newTracedBroker(t *testing.T) (*memBroker, broker2.Broker, *tracetest.SpanRecorder) {
	t.Helper()
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	mem := &memBroker{}
	b, err := New(WithBroker(mem), WithTracer(tp.Tracer("test")))
	require.NoError(t, err)
	return mem, b, rec
}

func spanByKind(spans []sdktrace.ReadOnlySpan, kind trace.SpanKind) sdktrace.ReadOnlySpan {
	for _, s := range spans {
		if s.SpanKind() == kind {
			return s
		}
	}
	return nil
}

func attr(s sdktrace.ReadOnlySpan, key attribute.Key) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func TestTrace_PublishInjectsContextAndConsumerContinuesTrace(t *testing.T) {
	mem, b, rec := newTracedBroker(t)

	var handlerCtx context.Context
	_, err := b.Subscribe(context.Background(), "script.create", func(ctx context.Context, _ broker2.Event) error {
		handlerCtx = ctx
		return nil
	})
	require.NoError(t, err)

	// 旧调用方传入 Header 为 nil 的消息
	require.NoError(t, b.Publish(context.Background(), "script.create", &broker2.Message{Body: []byte("x")}))
	require.NotNil(t, mem.published.Header)
	assert.NotEmpty(t, mem.published.Header["traceparent"], "Publish 应把链路上下文注入消息头")

	require.NoError(t, mem.handler(context.Background(), &memEvent{topic: "script.create", msg: mem.published, attempted: 1}))

	producer := spanByKind(rec.Ended(), trace.SpanKindProducer)
	consumer := spanByKind(rec.Ended(), trace.SpanKindConsumer)
	require.NotNil(t, producer)
	require.NotNil(t, consumer)
	assert.Equal(t, producer.SpanContext().TraceID(), consumer.SpanContext().TraceID(), "消费者应接上生产者的 trace")
	assert.Equal(t, producer.SpanContext().SpanID(), consumer.Parent().SpanID())
	assert.True(t, strings.Contains(consumer.Name(), "script.create"), "消费 span 名应带 topic，实际 %q", consumer.Name())
	assert.True(t, strings.Contains(producer.Name(), "script.create"), "生产 span 名应带 topic，实际 %q", producer.Name())
	v, ok := attr(consumer, "messaging.attempted")
	require.True(t, ok)
	assert.EqualValues(t, 1, v.AsInt64())
	assert.Equal(t, codes.Unset, consumer.Status().Code)
	assert.True(t, trace.SpanFromContext(handlerCtx).SpanContext().IsValid(), "handler 拿到的 ctx 应带消费 span")
}

func TestTrace_HandlerErrorMarksConsumerSpanError(t *testing.T) {
	mem, b, rec := newTracedBroker(t)
	_, err := b.Subscribe(context.Background(), "script.create", func(context.Context, broker2.Event) error {
		return errors.New("boom")
	})
	require.NoError(t, err)

	// 没有 Header 的旧消息也要能正常消费
	err = mem.handler(context.Background(), &memEvent{topic: "script.create", msg: &broker2.Message{Body: []byte("x")}, attempted: 1})
	assert.EqualError(t, err, "boom")

	consumer := spanByKind(rec.Ended(), trace.SpanKindConsumer)
	require.NotNil(t, consumer)
	assert.Equal(t, codes.Error, consumer.Status().Code)
	require.NotEmpty(t, consumer.Events())
	assert.Equal(t, "exception", consumer.Events()[0].Name)
}

func TestTrace_PublishErrorMarksProducerSpanError(t *testing.T) {
	mem, b, rec := newTracedBroker(t)
	mem.publishErr = errors.New("nsq down")

	err := b.Publish(context.Background(), "script.create", &broker2.Message{Body: []byte("x")})
	assert.EqualError(t, err, "nsq down")

	producer := spanByKind(rec.Ended(), trace.SpanKindProducer)
	require.NotNil(t, producer)
	assert.Equal(t, codes.Error, producer.Status().Code)
}

func TestTrace_NoTracerKeepsBehaviour(t *testing.T) {
	mem := &memBroker{}
	b, err := New(WithBroker(mem))
	require.NoError(t, err)
	var called bool
	_, err = b.Subscribe(context.Background(), "t", func(context.Context, broker2.Event) error {
		called = true
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, b.Publish(context.Background(), "t", &broker2.Message{Body: []byte("x")}))
	require.NoError(t, mem.handler(context.Background(), &memEvent{topic: "t", msg: mem.published}))
	assert.True(t, called)
	assert.Nil(t, mem.published.Header, "未配置链路追踪时不应改动消息")
}

// NSQ 重投是把**同一条消息**重新投递：Header 里的 traceparent 一个字节都不变，只有 Attempts 自增。
// 如果重投也 Extract 同一个 traceparent，5 次退避重投（90/180/270/360s）就会把原请求那条 trace
// 拉长到十几分钟——线上实测 icon_fetch 一个失败消息 5 次重投把 trace 撑到 1164s，而真实请求
// 只有 17ms。所以重投要新开一条 trace，用 link 指回触发它的那条，首次投递仍接上发布方。
func TestTrace_RedeliveryStartsNewTraceAndLinksToTrigger(t *testing.T) {
	mem, b, rec := newTracedBroker(t)

	var handlerCtx context.Context
	_, err := b.Subscribe(context.Background(), "script.icon_fetch", func(ctx context.Context, _ broker2.Event) error {
		handlerCtx = ctx
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, b.Publish(context.Background(), "script.icon_fetch", &broker2.Message{Body: []byte("x")}))
	producer := spanByKind(rec.Ended(), trace.SpanKindProducer)
	require.NotNil(t, producer)

	// 第 3 次投递（重投）
	require.NoError(t, mem.handler(context.Background(), &memEvent{topic: "script.icon_fetch", msg: mem.published, attempted: 3}))

	consumer := spanByKind(rec.Ended(), trace.SpanKindConsumer)
	require.NotNil(t, consumer)
	assert.NotEqual(t, producer.SpanContext().TraceID(), consumer.SpanContext().TraceID(),
		"重投必须新开一条 trace，不能续在原请求的 trace 上")
	assert.False(t, consumer.Parent().IsValid(), "重投的消费 span 不应带 parent（否则又回到原 trace）")
	links := consumer.Links()
	require.Len(t, links, 1, "重投应留下一根指回触发方的 link")
	assert.Equal(t, producer.SpanContext().TraceID(), links[0].SpanContext.TraceID())
	assert.Equal(t, producer.SpanContext().SpanID(), links[0].SpanContext.SpanID())
	v, ok := attr(consumer, "messaging.attempted")
	require.True(t, ok)
	assert.EqualValues(t, 3, v.AsInt64())
	assert.True(t, trace.SpanFromContext(handlerCtx).SpanContext().IsValid())
}

// Extract 的基底必须是调用方 ctx：换成 context.Background() 会把订阅方 ctx 里的值
// （logger 等）丢掉，消费函数的日志就会退回默认 logger。
type ctxMarkerKey struct{}

func TestTrace_SubscribeKeepsCallerContextValues(t *testing.T) {
	mem, b, rec := newTracedBroker(t)

	var firstCtx, retryCtx context.Context
	_, err := b.Subscribe(context.Background(), "script.icon_fetch", func(ctx context.Context, ev broker2.Event) error {
		if ev.Attempted() > 1 {
			retryCtx = ctx
		} else {
			firstCtx = ctx
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, b.Publish(context.Background(), "script.icon_fetch", &broker2.Message{Body: []byte("x")}))

	callerCtx := context.WithValue(context.Background(), ctxMarkerKey{}, "kept")
	require.NoError(t, mem.handler(callerCtx, &memEvent{topic: "script.icon_fetch", msg: mem.published, attempted: 1}))
	require.NoError(t, mem.handler(callerCtx, &memEvent{topic: "script.icon_fetch", msg: mem.published, attempted: 2}))

	assert.Equal(t, "kept", firstCtx.Value(ctxMarkerKey{}), "首次投递不能丢掉调用方 ctx 的值")
	assert.Equal(t, "kept", retryCtx.Value(ctxMarkerKey{}), "重投同样不能丢掉调用方 ctx 的值")
	_ = rec
}

// 订阅方传入的 ctx 上如果已经挂了 span（注册时的 ctx 可能带着），重投也不能继承它，
// 否则又回到「一条 trace 被无限续命」。
func TestTrace_RedeliveryDropsCallerSpan(t *testing.T) {
	mem, b, rec := newTracedBroker(t)
	_, err := b.Subscribe(context.Background(), "script.icon_fetch", func(context.Context, broker2.Event) error { return nil })
	require.NoError(t, err)
	require.NoError(t, b.Publish(context.Background(), "script.icon_fetch", &broker2.Message{Body: []byte("x")}))
	producer := spanByKind(rec.Ended(), trace.SpanKindProducer)
	require.NotNil(t, producer)

	callerSpanCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanID:     trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: trace.FlagsSampled,
	})
	callerCtx := trace.ContextWithSpanContext(context.Background(), callerSpanCtx)
	require.NoError(t, mem.handler(callerCtx, &memEvent{topic: "script.icon_fetch", msg: mem.published, attempted: 3}))

	consumer := spanByKind(rec.Ended(), trace.SpanKindConsumer)
	require.NotNil(t, consumer)
	assert.NotEqual(t, callerSpanCtx.TraceID(), consumer.SpanContext().TraceID(), "重投不能继承订阅方 ctx 上的 span")
	assert.False(t, consumer.Parent().IsValid())
	require.Len(t, consumer.Links(), 1, "重投仍要 link 回触发方")
	assert.Equal(t, producer.SpanContext().TraceID(), consumer.Links()[0].SpanContext.TraceID())
}
