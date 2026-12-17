package broker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cago-frame/cago/configs"
	"github.com/cago-frame/cago/pkg/logger"
	trace2 "github.com/cago-frame/cago/pkg/opentelemetry/trace"
	wrap2 "github.com/cago-frame/cago/pkg/utils/wrap"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	broker2 "github.com/cago-frame/cago/pkg/broker/broker"
)

type Type string

const (
	NSQ      Type = "nsq"
	EventBus Type = "event_bus"
	Kafka    Type = "kafka"
	// RedisStream 基于 Redis Stream 的消息队列
	RedisStream Type = "redis_stream"
)

// Config broker 基础配置。具体 broker 的配置（如 broker.nsq、broker.kafka）
// 由各 broker 子包在自己的 init() factory 里从 *configs.Config 中 Scan。
type Config struct {
	Type Type `yaml:"type"`
}

// NewWithConfig 根据配置构建 broker。要求用户已经通过
// `import _ "github.com/cago-frame/cago/pkg/broker/<type>"` 完成自注册。
// nsq 作为默认 broker 已由主包 default_nsq.go 内联注册。
func NewWithConfig(ctx context.Context, config *configs.Config, opts ...Option) (broker2.Broker, error) {
	cfg := &Config{}
	if err := config.Scan(ctx, "broker", cfg); err != nil {
		return nil, err
	}
	if cfg.Type == "" {
		return nil, errors.New("broker.type is empty")
	}
	f := GetFactory(string(cfg.Type))
	if f == nil {
		return nil, fmt.Errorf(
			"broker type %q not registered; please import the corresponding package, e.g. _ \"github.com/cago-frame/cago/pkg/broker/kafka\", _ \"github.com/cago-frame/cago/pkg/broker/redis_stream\" or _ \"github.com/cago-frame/cago/pkg/broker/event_bus\" (nsq 默认已注册)",
			cfg.Type,
		)
	}
	ret, err := f(ctx, config)
	if err != nil {
		return nil, err
	}
	opts = append(opts, WithBroker(ret))
	return New(opts...)
}

func New(opts ...Option) (broker2.Broker, error) {
	options := &Options{}
	for _, o := range opts {
		o(options)
	}
	ret := options.broker
	// logger
	wrapHandler := wrap2.New()
	wrapHandler.Wrap(func(ctx *wrap2.Context) {
		sctx := ctx.Context
		switch ctx.Name() {
		case "Subscribe":
			topic := ctx.Args(0).(string)
			options := ctx.Args(2).(broker2.SubscribeOptions)
			sctx = logger.WithContextLogger(sctx, logger.Ctx(sctx).With(
				zap.String("topic", topic), zap.String("group", options.Group),
				// 请求开始时间
				zap.Time("start_time", time.Now()),
			))

			defer func() {
				if r := recover(); r != nil {
					logger.Ctx(ctx).Error("broker subscribe panic",
						zap.String("topic", topic), zap.String("group", options.Group),
						zap.Any("recover", r), zap.StackSkip("stack", 3))
				}
			}()
			ctx = ctx.WithContext(sctx)
		}
		ctx.Next()
	})
	if options.tracer != nil {
		wrapHandler.Wrap(func(ctx *wrap2.Context) {
			sctx := ctx.Context
			switch ctx.Name() {
			case "Publish":
				topic := ctx.Args(0).(string)
				data := ctx.Args(1).(*broker2.Message)
				// span 名带 topic，便于在链路里区分是哪条消息
				sctx, span := options.tracer.Start(sctx, "Broker.Publish "+topic,
					trace.WithAttributes(
						attribute.String("messaging.system", ret.String()),
						attribute.String("messaging.operation", "publish"),
						attribute.String("messaging.destination", topic),
						attribute.String("messaging.destination_kind", "queue"),
					),
					trace.WithSpanKind(trace.SpanKindProducer),
				)
				defer span.End()
				if data.Header == nil {
					data.Header = make(map[string]string)
				}
				otel.GetTextMapPropagator().Inject(sctx, propagation.MapCarrier(data.Header))
				ctx = ctx.WithContext(sctx)
				ctx.Next()
				recordSpanError(span, ctx.IsAbort())
				return
			case "Subscribe":
				event := ctx.Args(1).(broker2.Event)
				soptions := ctx.Args(2).(broker2.SubscribeOptions)
				// 旧消息没有 Header，Extract 对 nil map 是安全的（取不到就新开一条 trace）。
				// 基底用 sctx 而不是 Background：Extract 只负责把远程 span context 读出来，sctx 里的
				// 值（logger 等）要原样留给消费方。
				remote := otel.GetTextMapPropagator().Extract(sctx, propagation.MapCarrier(event.Message().Header))
				opts := []trace.SpanStartOption{
					trace.WithAttributes(
						attribute.String("messaging.system", ret.String()),
						attribute.String("messaging.operation", "process"),
						attribute.String("messaging.destination", event.Topic()),
						attribute.String("messaging.destination_kind", "queue"),
						attribute.String("messaging.group", soptions.Group),
						attribute.Int("messaging.attempted", event.Attempted()),
					),
					trace.WithSpanKind(trace.SpanKindConsumer),
				}
				if event.Attempted() > 1 {
					// 重投是**同一条消息**再投一次：Body/Header 一个字节都不变，只有 Attempts 自增，
					// 所以每次重投 Extract 到的 traceparent 都一样。若照旧续在它上面，一次失败消息的
					// 5 次退避重投（90/180/270/360s）就会全部追加进原请求那条 trace，把 trace 时长撑到
					// 十几分钟（线上实测 icon_fetch 1164s，而真实请求只有 17ms），所有按耗时看的指标失真。
					// 这里让重投新开一条 trace，并用 link 指回触发它的那条，因果仍然可追。
					if sc := trace.SpanContextFromContext(remote); sc.IsValid() {
						opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc}))
					}
					// 订阅方拿到的 ctx 上可能已经挂着一个 span（注册时传入的 ctx），这里一并清掉，
					// 保证重投一定是新 trace；只清 span，值保留。
					sctx = trace.ContextWithSpanContext(sctx, trace.SpanContext{})
				} else {
					// 首次投递照旧接上发布方，能看出这条消息是被哪个请求触发的
					sctx = remote
				}
				sctx, span := options.tracer.Start(sctx, "Broker.Subscribe "+event.Topic(), opts...)
				defer span.End()
				sctx = logger.WithContextLogger(sctx, logger.Ctx(sctx).With(
					trace2.LoggerLabel(sctx)...,
				))
				ctx = ctx.WithContext(sctx)
				ctx.Next()
				// 处理失败要标成 Error：尾部采样按「失败必采」才能留下这条链路
				recordSpanError(span, ctx.IsAbort())
				return
			}
			ctx.Next()
		})
	}
	return newWrap(ret, wrapHandler, options), nil
}

// recordSpanError 把发布/消费的失败记到 span 上
func recordSpanError(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
