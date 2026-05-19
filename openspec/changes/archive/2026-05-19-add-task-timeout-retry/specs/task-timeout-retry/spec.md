## ADDED Requirements

### Requirement: Task-level timeout configuration
The system SHALL allow the caller to specify a `Timeout` field on `taskqueue.Task`. When `Timeout` is a positive duration, the Broker SHALL pass `asynq.Timeout(d)` as an enqueue option. When `Timeout` is zero, the Broker SHALL NOT pass a timeout option, deferring to the next priority level.

#### Scenario: Task with explicit timeout
- **WHEN** a Task is published with `Timeout = 10 * time.Second`
- **THEN** the asynq task is enqueued with `asynq.Timeout(10s)` option

#### Scenario: Task with zero timeout
- **WHEN** a Task is published with `Timeout = 0` (zero value)
- **THEN** the Broker does not pass `asynq.Timeout()` and defers to BrokerConfig default or asynq built-in default

### Requirement: Task-level max retry configuration
The system SHALL allow the caller to specify a `MaxRetry *int` field on `taskqueue.Task`. When `MaxRetry` is non-nil, the Broker SHALL pass `asynq.MaxRetry(*n)` as an enqueue option. When `MaxRetry` is nil, the Broker SHALL NOT pass a max retry option, deferring to the next priority level.

#### Scenario: Task with explicit max retry
- **WHEN** a Task is published with `MaxRetry = ptr(3)`
- **THEN** the asynq task is enqueued with `asynq.MaxRetry(3)` option

#### Scenario: Task with max retry set to zero
- **WHEN** a Task is published with `MaxRetry = ptr(0)`
- **THEN** the asynq task is enqueued with `asynq.MaxRetry(0)` option (no retries)

#### Scenario: Task with nil max retry
- **WHEN** a Task is published with `MaxRetry = nil`
- **THEN** the Broker does not pass `asynq.MaxRetry()` and defers to BrokerConfig default or asynq built-in default

### Requirement: Broker-level default timeout
The system SHALL allow `BrokerConfig.DefaultTimeout` to specify a Broker-wide default timeout. When a Task's `Timeout` is zero and `BrokerConfig.DefaultTimeout` is positive, the Broker SHALL use `DefaultTimeout` as the enqueue timeout option.

#### Scenario: Task without timeout, broker has default
- **WHEN** a Task is published with `Timeout = 0` and `BrokerConfig.DefaultTimeout = 30s`
- **THEN** the asynq task is enqueued with `asynq.Timeout(30s)` option

#### Scenario: Task with timeout overrides broker default
- **WHEN** a Task is published with `Timeout = 10s` and `BrokerConfig.DefaultTimeout = 30s`
- **THEN** the asynq task is enqueued with `asynq.Timeout(10s)` option (Task wins)

#### Scenario: Neither task nor broker specifies timeout
- **WHEN** a Task is published with `Timeout = 0` and `BrokerConfig.DefaultTimeout = 0`
- **THEN** no timeout option is passed, asynq uses its built-in default

### Requirement: Broker-level default max retry
The system SHALL allow `BrokerConfig.DefaultMaxRetry *int` to specify a Broker-wide default max retry. When a Task's `MaxRetry` is nil and `BrokerConfig.DefaultMaxRetry` is non-nil, the Broker SHALL use `DefaultMaxRetry` as the enqueue max retry option.

#### Scenario: Task without max retry, broker has default
- **WHEN** a Task is published with `MaxRetry = nil` and `BrokerConfig.DefaultMaxRetry = ptr(5)`
- **THEN** the asynq task is enqueued with `asynq.MaxRetry(5)` option

#### Scenario: Task with max retry overrides broker default
- **WHEN** a Task is published with `MaxRetry = ptr(2)` and `BrokerConfig.DefaultMaxRetry = ptr(5)`
- **THEN** the asynq task is enqueued with `asynq.MaxRetry(2)` option (Task wins)

#### Scenario: Neither task nor broker specifies max retry
- **WHEN** a Task is published with `MaxRetry = nil` and `BrokerConfig.DefaultMaxRetry = nil`
- **THEN** no max retry option is passed, asynq uses its built-in default (25)

### Requirement: Backward compatibility
The change SHALL be fully backward compatible. All existing code that constructs `taskqueue.Task` or `asynqbroker.BrokerConfig` without the new fields SHALL compile and behave identically to before (new fields default to zero/nil, meaning "not set").

#### Scenario: Existing code without new fields
- **WHEN** existing code publishes `&taskqueue.Task{Type: "x", Payload: p, Queue: "q"}` without Timeout or MaxRetry
- **THEN** behavior is identical to before the change: asynq uses its built-in defaults
