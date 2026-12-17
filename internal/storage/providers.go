package storage

import "github.com/mtariq99/retrievion/models"

// ProvideRedis is the Wire provider: it returns a cleanup that closes the client.
func ProvideRedis(cfg *models.Config) (*RedisClient, func(), error) {
	c, err := NewRedis(cfg)
	if err != nil {
		return nil, nil, err
	}
	return c, func() { _ = c.Close() }, nil
}

// ProvideRabbitMQ is the Wire provider: it returns a cleanup that closes the connection.
func ProvideRabbitMQ(cfg *models.Config) (*RabbitMQQueue, func(), error) {
	q, err := NewRabbitMQQueue(cfg)
	if err != nil {
		return nil, nil, err
	}
	return q, func() { _ = q.Close() }, nil
}
