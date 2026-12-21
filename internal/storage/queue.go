package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/models"
	amqp "github.com/rabbitmq/amqp091-go"
)

type Queue interface {
	Publish(ctx context.Context, routingKey string, body []byte) error
	Consume(ctx context.Context, queueName string, handler func([]byte) error) error
}

type RetryConsumer interface {
	ConsumeWithRetry(ctx context.Context, opts RetryOptions, handler func(context.Context, []byte) error) error
}

type rabbitPublisher struct {
	mu      sync.Mutex
	channel *amqp.Channel
	returns chan amqp.Return
}

type RabbitMQQueue struct {
	conn    *amqp.Connection
	channel *amqp.Channel

	publishers []*rabbitPublisher
	nextPub    atomic.Uint64
	closed     atomic.Bool
}

func NewRabbitMQQueue(config *models.Config) (*RabbitMQQueue, error) {
	conn, err := amqp.Dial(config.RabbitMQ.URL)
	if err != nil {
		return nil, fmt.Errorf("connect to rabbitmq: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("create rabbitmq channel: %w", err)
	}
	q := &RabbitMQQueue{
		conn:    conn,
		channel: ch,
	}
	for i := 0; i < consts.RabbitMQPublisherChannels; i++ {
		pubCh, err := conn.Channel()
		if err != nil {
			_ = q.Close()
			return nil, fmt.Errorf("create rabbitmq publisher channel %d: %w", i, err)
		}
		if err := pubCh.Confirm(false); err != nil {
			_ = pubCh.Close()
			_ = q.Close()
			return nil, fmt.Errorf("enable publisher confirms on channel %d: %w", i, err)
		}
		q.publishers = append(q.publishers, &rabbitPublisher{
			channel: pubCh,
			returns: pubCh.NotifyReturn(make(chan amqp.Return, 1)),
		})

	}
	if err := q.declareTopology(); err != nil {
		_ = q.Close()
		return nil, err
	}

	return q, nil
}

func ProvideRabbitMQURL(cfg *models.Config) string {
	return cfg.RabbitMQ.URL
}

func ProvideQueue(q *RabbitMQQueue) Queue {
	return q
}

func (q *RabbitMQQueue) declareTopology() error {
	// 1. Declare the dead-letter exchange first
	if err := q.channel.ExchangeDeclare(
		consts.IngestionDeadLetterExchangeName, // name
		"direct",                               // type
		true,                                   // durable
		false,                                  // auto deleted
		false,                                  // internal
		false,                                  // no wait
		nil,                                    // args

	); err != nil {
		return fmt.Errorf("declare dead-letter exchange: %w", err)
	}
	// 2. Declare the dead-letter queue
	dld, err := q.channel.QueueDeclare(
		consts.IngestionDeadLetterQueueName, // name
		true,                                // durable
		false,                               // delete when un used
		false,                               // exclusive
		false,                               // no wait
		nil,                                 // args

	)
	if err != nil {
		return fmt.Errorf("declare dead-letter queue: %w", err)
	}
	// 3. Bind dead-letter queue to dead-letter exchange
	if err := q.channel.QueueBind(
		dld.Name,
		consts.IngestionDeadLetterRoutingKey,
		consts.IngestionDeadLetterExchangeName,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("bind dead-letter queue: %w", err)
	}

	// 4. Declare the main exchange
	if err := q.channel.ExchangeDeclare(
		consts.IngestionExchangeName,
		"direct",
		true,
		false,
		false,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("declare main exchange: %w", err)
	}
	// 5. Declare the main queue, wired to dead-letter on Nack/expiry
	mainQueueArgs := amqp.Table{
		"x-dead-letter-exchange":    consts.IngestionDeadLetterExchangeName,
		"x-dead-letter-routing-key": consts.IngestionDeadLetterRoutingKey,
	}
	mainQueue, err := q.channel.QueueDeclare(
		consts.IngestionQueueName,
		true,          // durable
		false,         // delete when unused
		false,         // exclusive
		false,         // no-wait
		mainQueueArgs, // args — this is what links it to the DLX
	)
	if err != nil {
		return fmt.Errorf("declare main queue: %w", err)
	}
	// 6. Bind main queue to main exchange
	if err := q.channel.QueueBind(
		mainQueue.Name,
		consts.IngestionRoutingKey,
		consts.IngestionExchangeName,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("bind main queue: %w", err)
	}

	// Declare ingestion retry queue.
	// Messages wait for the TTL, then return to the main ingestion queue.
	retryQueue, err := q.channel.QueueDeclare(
		consts.IngestionRetryQueueName,
		true,
		false,
		false,
		false,
		amqp.Table{
			"x-message-ttl":             int32(consts.IngestionRetryDelay.Milliseconds()),
			"x-dead-letter-exchange":    consts.IngestionExchangeName,
			"x-dead-letter-routing-key": consts.IngestionRoutingKey,
		},
	)
	if err != nil {
		return fmt.Errorf("declare ingestion retry queue: %w", err)
	}

	if err := q.channel.QueueBind(retryQueue.Name, consts.IngestionRetryRoutingKey, consts.IngestionExchangeName, false, nil); err != nil {
		return fmt.Errorf("bind ingestion retry queue: %w", err)
	}
	return q.declareInvitationTopology()
}

func (q *RabbitMQQueue) declareInvitationTopology() error {
	ch := q.channel
	if err := ch.ExchangeDeclare(
		consts.InvitationExchange,
		"direct",
		true,
		false,
		false,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("declare invitation exchange: %w", err)
	}
	// main queue
	if _, err := ch.QueueDeclare(consts.InvitationQueue, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare invitation queue: %w", err)
	}
	if err := ch.QueueBind(consts.InvitationQueue, consts.InvitationRoutingKey, consts.InvitationExchange, false, nil); err != nil {
		return err
	}

	// retry queue: messages wait here, then dead-letter back to the main queue
	if _, err := ch.QueueDeclare(consts.InvitationRetryQueue, true, false, false, false, amqp.Table{
		"x-message-ttl":             int32(consts.InvitationRetryDelay.Milliseconds()),
		"x-dead-letter-exchange":    consts.InvitationExchange,
		"x-dead-letter-routing-key": consts.InvitationRoutingKey,
	}); err != nil {
		return fmt.Errorf("declare invitation retry queue: %w", err)
	}
	if err := ch.QueueBind(consts.InvitationRetryQueue, consts.InvitationRetryRoutingKey, consts.InvitationExchange, false, nil); err != nil {
		return err
	}

	// dead queue: nobody consumes it, you inspect it in the management UI
	if _, err := ch.QueueDeclare(consts.InvitationDeadQueue, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare invitation dead queue: %w", err)
	}

	if err := ch.QueueBind(consts.InvitationDeadQueue, consts.InvitationDeadRoutingKey, consts.InvitationExchange, false, nil); err != nil {
		return err
	}

	return nil
}

func (q *RabbitMQQueue) publisher() (*rabbitPublisher, error) {
	if q.closed.Load() {
		return nil, fmt.Errorf("rabbitmq queue is closed")
	}
	if len(q.publishers) == 0 {
		return nil, fmt.Errorf("rabbitmq publisher pool is empty")
	}
	index := (q.nextPub.Add(1) - 1) % uint64(len(q.publishers))
	return q.publishers[index], nil
}

func (q *RabbitMQQueue) resetPublisherLocked(p *rabbitPublisher) error {
	old := p.channel
	p.channel = nil
	p.returns = nil
	if old != nil {
		_ = old.Close()
	}
	if q.closed.Load() {
		return fmt.Errorf("rabbitmq queue is closed; cannot replace publisher channel")
	}

	if q.conn == nil || q.conn.IsClosed() {
		return fmt.Errorf("rabbitmq connection is closed; cannot replace publisher channel")
	}

	ch, err := q.conn.Channel()
	if err != nil {
		return fmt.Errorf("create replacement publisher channel: %w", err)
	}

	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return fmt.Errorf("enable confirms on replacement publisher channel: %w", err)
	}

	p.channel = ch
	p.returns = ch.NotifyReturn(make(chan amqp.Return, 1))

	return nil
}

func (q *RabbitMQQueue) publishConfirmed(ctx context.Context, exchange string, routingKey string, message amqp.Publishing) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	p, err := q.publisher()
	if err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// Close may have started after this publisher was selected.
	if q.closed.Load() {
		return fmt.Errorf("rabbitmq queue is closed")
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if p.channel == nil || p.returns == nil {
		if err := q.resetPublisherLocked(p); err != nil {
			return fmt.Errorf("restore rabbitmq publisher channel: %w", err)
		}
	}

	// Discard any stale return notifications before starting a new publish.
	for {
		select {
		case _, ok := <-p.returns:
			if !ok {
				resetErr := q.resetPublisherLocked(p)
				if resetErr != nil {
					return fmt.Errorf("publisher return stream closed; reset failed: %w", resetErr)
				}
				return fmt.Errorf("publisher return notification stream closed")
			}
		default:
			goto drained
		}
	}

drained:
	publishCtx, cancel := context.WithTimeout(ctx, consts.RabbitMQPublishTimeout)
	defer cancel()

	conf, err := p.channel.PublishWithDeferredConfirmWithContext(
		publishCtx,
		exchange,
		routingKey,
		true,  // mandatory
		false, // immediate
		message,
	)
	if err != nil {
		resetErr := q.resetPublisherLocked(p)
		if resetErr != nil {
			return fmt.Errorf(
				"publish message to %q: %w; reset publisher channel: %v",
				routingKey,
				err,
				resetErr,
			)
		}
		return fmt.Errorf("publish message to %q: %w", routingKey, err)
	}

	acked, waitErr := conf.WaitContext(publishCtx)
	if waitErr != nil {
		// The broker may still send a mandatory return after our context
		// expires. Retire this channel so that return cannot be attributed
		// to a later publish.
		resetErr := q.resetPublisherLocked(p)
		if resetErr != nil {
			return fmt.Errorf(
				"wait for broker confirmation: %w; reset publisher channel: %v",
				waitErr,
				resetErr,
			)
		}
		return fmt.Errorf("wait for broker confirmation: %w", waitErr)
	}

	select {
	case returned, ok := <-p.returns:
		if !ok {
			resetErr := q.resetPublisherLocked(p)
			if resetErr != nil {
				return fmt.Errorf("publisher return stream closed; reset failed: %w", resetErr)
			}
			return fmt.Errorf("rabbitmq return notification channel closed")
		}

		if returned.MessageId != message.MessageId {
			resetErr := q.resetPublisherLocked(p)
			if resetErr != nil {
				return fmt.Errorf(
					"unexpected returned message %q; reset publisher channel: %v",
					returned.MessageId,
					resetErr,
				)
			}
			return fmt.Errorf(
				"unexpected returned message %q while publishing %q",
				returned.MessageId,
				message.MessageId,
			)
		}

		return fmt.Errorf(
			"rabbitmq returned unroutable message %q (reply code %d: %s)",
			returned.MessageId,
			returned.ReplyCode,
			returned.ReplyText,
		)
	default:
	}

	if !acked {
		return fmt.Errorf("broker negatively acknowledged message %q", message.MessageId)
	}

	return nil
}

func (q *RabbitMQQueue) Publish(ctx context.Context, routingKey string, body []byte) error {
	return q.publishConfirmed(
		ctx,
		consts.IngestionExchangeName,
		routingKey,
		amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			MessageId:    uuid.NewString(),
			Body:         body,
		},
	)
}

func (q *RabbitMQQueue) PublishInvitation(ctx context.Context, messageID string, body []byte) error {
	return q.publishConfirmed(
		ctx,
		consts.InvitationExchange,
		consts.InvitationRoutingKey,
		amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			MessageId:    messageID,
			Headers:      amqp.Table{"x-attempt": int32(1)},
			Body:         body,
		},
	)
}

var ErrPermanent = errors.New("permanent failure")

type RetryOptions struct {
	Queue        string
	Exchange     string
	RetryKey     string
	DeadKey      string
	DeadExchange string
	MaxAttempts  int
	Concurrency  int
}

func (q *RabbitMQQueue) ConsumeWithRetry(ctx context.Context, opts RetryOptions, handler func(ctx context.Context, body []byte) error) error {
	if opts.Queue == "" {
		return errors.New("retry consumer queue must not be empty")
	}
	if opts.Exchange == "" || opts.RetryKey == "" || opts.DeadKey == "" {
		return errors.New("retry exchange and routing keys must not be empty")
	}
	if opts.MaxAttempts < 1 {
		return errors.New("max retry attempts must be at least 1")
	}
	if opts.Concurrency < 1 {
		return errors.New("retry consumer concurrency must be at least 1")
	}

	ch, err := q.conn.Channel()
	if err != nil {
		return fmt.Errorf("open consumer channel: %w", err)
	}

	consumerTag := "retry-" + uuid.NewString()
	if err := ch.Qos(opts.Concurrency, 0, false); err != nil {
		_ = ch.Close()
		return fmt.Errorf("set qos: %w", err)
	}

	deliveries, err := ch.Consume(opts.Queue, consumerTag, false, false, false, false, nil)
	if err != nil {
		_ = ch.Close()
		return fmt.Errorf("start consuming queue %q: %w", opts.Queue, err)
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	var wg sync.WaitGroup
	workerErr := make(chan error, 1)
	sem := make(chan struct{}, opts.Concurrency)

	// Stop new deliveries, ask in-flight handlers to stop, and let workers
	// finish while the channel is still open. Closing the channel then
	// requeues anything left unacknowledged.
	defer func() {
		_ = ch.Cancel(consumerTag, false)
		cancelWorkers()
		wg.Wait()
		_ = ch.Close()
	}()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case err := <-workerErr:
			return err

		case d, ok := <-deliveries:
			if !ok {
				return errors.New("delivery channel closed")
			}

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}

			wg.Add(1)
			go func(d amqp.Delivery) {
				defer wg.Done()
				defer func() { <-sem }()

				if err := processWithRetry(workerCtx, q, opts, d, handler); err != nil {
					select {
					case workerErr <- fmt.Errorf("process delivery %q: %w", d.MessageId, err):
					default:
					}
				}
			}(d)
		}
	}
}

func processWithRetry(ctx context.Context, q *RabbitMQQueue, opts RetryOptions, delivery amqp.Delivery, handler func(ctx context.Context, body []byte) error) error {
	err := handler(ctx, delivery.Body)
	if err == nil {
		if ackErr := delivery.Ack(false); ackErr != nil {
			return fmt.Errorf("ack successful delivery: %w", ackErr)
		}
		return nil
	}

	attempt := 1
	if v, ok := delivery.Headers["x-attempt"].(int32); ok {
		attempt = int(v)
	}

	key := opts.RetryKey
	headers := amqp.Table{
		"x-attempt": int32(attempt + 1),
	}

	if errors.Is(err, ErrPermanent) || attempt >= opts.MaxAttempts {
		key = opts.DeadKey
		headers = amqp.Table{
			"x-attempt":        int32(attempt),
			"x-failure-reason": err.Error(),
		}
	}

	exchange := opts.Exchange

	if key == opts.DeadKey && opts.DeadExchange != "" {
		exchange = opts.DeadExchange
	}

	publishErr := q.publishConfirmed(
		ctx,
		exchange,
		key,
		amqp.Publishing{
			ContentType:  delivery.ContentType,
			DeliveryMode: amqp.Persistent,
			MessageId:    delivery.MessageId,
			Headers:      headers,
			Body:         delivery.Body,
		},
	)
	if publishErr != nil {
		if nackErr := delivery.Nack(false, true); nackErr != nil {
			return fmt.Errorf("publish replacement failed: %v; nack original failed: %w", publishErr, nackErr)
		}
		return fmt.Errorf("publish replacement: %w", publishErr)
	}

	if ackErr := delivery.Ack(false); ackErr != nil {
		return fmt.Errorf("ack original after replacement publish: %w", ackErr)
	}

	return nil
}

func (q *RabbitMQQueue) Consume(ctx context.Context, queueName string, handler func([]byte) error) error {
	deliveries, err := q.channel.Consume(
		queueName,
		"",    // consumer tag (auto-generated)
		false, // auto-ack — false, we ack manually
		false, // exclusive
		false, // no-local
		false, // no-wait
		nil,   // args
	)
	if err != nil {
		return fmt.Errorf("start consuming: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case d, ok := <-deliveries:
			if !ok {
				return fmt.Errorf("delivery channel closed")
			}

			if err := handler(d.Body); err != nil {
				if nackErr := d.Nack(false, false); nackErr != nil {
					return fmt.Errorf(
						"nack failed message: %w (handler error: %v)",
						nackErr,
						err,
					)
				}
				continue
			}

			if err := d.Ack(false); err != nil {
				return fmt.Errorf("ack message: %w", err)
			}
		}
	}
}

func (q *RabbitMQQueue) Close() error {
	q.closed.Store(true)

	var firstErr error

	if q.channel != nil {
		if err := q.channel.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close consumer channel: %w", err)
		}
	}

	for i, p := range q.publishers {
		p.mu.Lock()

		if p.channel != nil {
			if err := p.channel.Close(); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("close publisher channel %d: %w", i, err)
			}
			p.channel = nil
			p.returns = nil
		}

		p.mu.Unlock()
	}

	if q.conn != nil {
		if err := q.conn.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close rabbitmq connection: %w", err)
		}
	}

	return firstErr
}

func MarshalIngestionJob(jobID, documentID, versionID string) ([]byte, error) {
	return json.Marshal(map[string]string{
		"job_id":      jobID,
		"document_id": documentID,
		"version_id":  versionID,
	})
}
