# Flow Orchestrator Guides

Welcome to the Flow Orchestrator Guides section. These guides provide in-depth information on specific features and use cases, helping you get the most out of Flow Orchestrator.

## Available Guides

### Core Features

- [**Middleware System**](./middleware.md) - Using and creating middleware for cross-cutting concerns
- [**Persistence Layer**](./persistence.md) - Saving and resuming workflow state
- [**Performance Optimization**](./performance-optimization.md) - Optimizing memory and processing performance
- [**Observability (OpenTelemetry Metrics)**](./observability.md) - Exporting the engine's metrics to an OTel backend, API-only

### Usage Patterns

- [**Workflow Patterns**](./workflow-patterns.md) - Common patterns and best practices for workflow design
- [**Sub-workflows & Approvals**](./sub-workflows.md) - Composition: a node that spawns/awaits a child workflow, and the approval gate (M19)
- [**Prepared Direct Drives**](./direct-drive.md) - Durable cancellation, drain and recovery for unqueued SQLite workflows
- [**Work Dispatch**](./dispatch.md) - Competing-consumers job queue over the multi-process SQLite store (M17)
- [**Scheduling & Concurrency Caps**](./scheduling.md) - Cron/interval/one-shot schedules + "K of type X running at once" caps (M20)
- [**Dynamic Fan-out**](./fanout.md) - Map a branch action over N runtime-discovered items → N parallel branches → fan-in (M21)
- [**Durable Node Retries**](./durable-retries.md) - Crash- and clock-safe retry budgets, unknown outcomes, the host loop (M26)
- [**Error Handling**](./error-handling.md) - Strategies for handling errors in workflows
- [**Benchmarks**](./benchmarks.md) - Performance benchmarks and analysis

## Recommended Reading Order

If you're new to Flow Orchestrator, we recommend reading the guides in this order:

1. **Workflow Patterns** - Learn common workflow structures and how to implement them
2. **Middleware System** - Understand how to add behaviors like logging, retries, and timeouts
3. **Error Handling** - Learn strategies for dealing with failures
4. **Persistence Layer** - Understand how to make your workflows durable
5. **Performance Optimization** - Learn how to optimize workflows for high performance

## Most Common Tasks

Here are quick references for common tasks:

### Adding Retry Capability

```go
// Using middleware
action := workflow.RetryMiddleware(3, time.Second)(myAction)

// Using node configuration
builder.AddNode("my-node").
    WithAction(myAction).
    WithRetries(3)
```

### Persisting Workflow State

```go
// Create a store
store, err := workflow.NewFlatBuffersStore("./workflow_data")
if err != nil {
    log.Fatalf("Failed to create store: %v", err)
}

// Put the store on the builder; FromBuilder carries it onto the *Workflow.
builder.WithWorkflowID("my-workflow").WithStore(store)

wf, err := workflow.FromBuilder(builder)
if err != nil {
    log.Fatalf("Failed to build workflow: %v", err)
}

// Execute with persistence
err = wf.Execute(context.Background())
```

### Adding Logging

```go
// Create a logging middleware
loggingMiddleware := workflow.LoggingMiddleware()

// Apply to an action
action := loggingMiddleware(myAction)
```

### Creating a Composite Action

```go
// Create a composite action from multiple actions (variadic — not a slice)
compositeAction := workflow.NewCompositeAction(
    validateAction,
    processAction,
    saveAction,
)
```

### Conditional Execution

```go
// Create a conditional action
conditionalAction := func(ctx context.Context, data *workflow.WorkflowData) error {
    shouldExecute, _ := data.GetBool("should_execute")
    if shouldExecute {
        return executeAction.Execute(ctx, data)
    }
    return nil
}
```

## Advanced Topics

For more advanced usage, check out these sections:

- [Memory Management](./performance-optimization.md#memory-management) - Learn about the arena allocator and string interning
- [Concurrent Execution](./performance-optimization.md#concurrent-data-structures) - Optimize workflow execution with parallelism
- [Custom Middleware](./middleware.md#creating-custom-middleware) - Create your own middleware for specialized needs
- [Custom Storage](./persistence.md#creating-custom-storage) - Implement your own storage backends 