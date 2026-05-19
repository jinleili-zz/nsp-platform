## 1. Core Type Changes

- [x] 1.1 Add `Timeout time.Duration` and `MaxRetry *int` fields to `taskqueue.Task` struct in `taskqueue/task.go`
- [x] 1.2 Add `DefaultTimeout time.Duration` and `DefaultMaxRetry *int` fields to `BrokerConfig` struct in `taskqueue/asynqbroker/logging.go`

## 2. Publish Logic

- [x] 2.1 Modify `Broker.Publish` in `taskqueue/asynqbroker/broker.go` to implement priority merge logic: Task field > BrokerConfig default > asynq built-in default for both Timeout and MaxRetry options

## 3. Unit Tests

- [x] 3.1 Add test cases in `taskqueue/asynqbroker/broker_consumer_test.go` covering: task with explicit timeout/retry, task with zero/nil fields falling back to broker defaults, task fields overriding broker defaults, and neither set (asynq defaults used)

## 4. Example Update

- [x] 4.1 Update `examples/taskqueue-reply-demo/cmd/producer/main.go` to demonstrate publishing tasks with explicit Timeout and MaxRetry fields
