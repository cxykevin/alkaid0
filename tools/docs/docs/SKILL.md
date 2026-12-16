# dynworkflow Usage

## Purpose

Use `dynworkflow` to define and run dynamic workflows composed of multiple nodes. Nodes can execute regular Python logic or call `Agent` and `MultiAgent`.

## Import

```python
import dynworkflow as d
```

## Create a Flow

```python
flow = d.Flow("workflow-id")
```

The positional argument is the workflow ID. Agent connectivity is resolved by the runtime configuration; under Alkaid0 the runtime injects the ACP connection automatically, so do not hard-code agent endpoints or keys.

## Define Nodes

```python
@flow.node("Node Name")
def node_name(value: int) -> d.NodeResult:
    return d.Result(value)
```

Calling a node function does not execute it immediately. It returns an `Execute` task. You may provide only part of the declared arguments; the node keeps those values until later calls fill the remaining arguments:

```python
@flow.node("Two Values")
def two_values(val1: int, val2: int) -> d.NodeResult:
    return d.Result(val1 + val2)

flow.run(two_values(val1=1), two_values(val2=2))       # both tasks fill the same node before it runs
```

A node is scheduled only after every declared argument has been filled. If `val1` and `val2` are declared, supplying only `val1` does not run the node or any downstream nodes; a later call must supply `val2` first. Default-valued parameters are considered filled by their defaults.

Supported node return values:

- `None`: finish the node.
- `d.Result(value)`: store the node result (`dynworkflow >= 0.1.4`).
- One downstream task: continue with one node.
- A `list` or `tuple` of downstream tasks: continue with multiple nodes.
- A combination such as `return d.Result(value), next_node(x=value)`: store the result **and** schedule downstream nodes. A node may return at most one `Result`, and a `Result` never blocks downstream scheduling.

```python
@flow.node("Summarize and continue")
def summarize_and_continue() -> d.NodeResult:
    summary = build_summary()
    return d.Result(summary), report(summary=summary)
```

The stored result is available through `Result.result()`. It is also the `Result:` value shown under the node when reading the workflow view (`@temp/run/<n>`), so keep it serializable (non-serializable values are reported as their `str()` form).

## Call Agents

Define a node as a generator when it needs an agent:

```python
@flow.node("Summarize")
def summarize() -> d.TaskGenerator:
    result = yield d.Agent(
        "Summarize the documents",
        model="",
        path="docs/test",
    )
    return d.Result(result)
```

The value received from `yield` is an `AgentReply`. It behaves like the original agent result (a string, or a structured value when `structure_output=True`) and also exposes `session_id` and `send(prompt)`, so the same conversation can be continued. Use `MultiAgent` for multiple concurrent agent requests:

```python
@flow.node("Calculate")
def calculate() -> d.TaskGenerator:
    results = yield d.MultiAgent(
        d.Agent("Calculate 1 + 1"),
        d.Agent("Calculate 2 + 2"),
    )
    return d.Result(results)
```

## Continue a Conversation

`yield d.Agent(...)` returns an `AgentReply` carrying the ACP `session_id`; call `send(prompt)` on it to append another user message to the same conversation. The value received from yielding `send` is another `AgentReply`, so sends can be chained:

```python
@flow.node("Chat")
def chat() -> d.TaskGenerator:
    reply = yield d.Agent("Start the conversation")
    assert reply.session_id
    next_reply = yield reply.send("Continue")
    return d.Result(next_reply)
```

- `send` reuses the original `Agent`'s `model`, `path`, `structure_output` and ACP connection settings, and counts as a new agent call in the node (its `callIndex` increases).
- Each send opens a fresh connection, resumes the existing session with `session/resume`, and sends a new `session/prompt`.
- The same conversation cannot run concurrent sends; wait for the previous send to finish. `MultiAgent` results do not support `send`.
- Send results are cached by prompt hash (`dynworkflow >= 0.1.6`). On re-run, completed agent/send steps are skipped and execution resumes from the first pending or not-yet-executed send; a node that finishes while an unfinished send remains in cache raises an error.

## Pass Values Between Nodes

```python
@flow.node("Start")
def start() -> d.NodeResult:
    return next_step(val1=1)

@flow.node("Next")
def next_step(val1: int, val2: int) -> d.NodeResult:
    return d.Result(val1 + val2)

# The downstream node remains pending until both val1 and val2 are filled.
flow.run(start())
```

A node can return multiple downstream tasks:

```python
return first(value=1), second(value=2)
```

## Run a Workflow

Independent nodes run concurrently. When a node fails, it is immediately marked `error` and reported when reporting is enabled, but sibling nodes continue running. After all nodes finish, collected failures are raised together as an `ExceptionGroup`. A prompt refused or cancelled by the host raises an error that includes the host's `error_msg` when one was reported (`dynworkflow >= 0.1.6`).

```python
flow.run(start())
```

`Flow.run` also listens for JSONL control commands on stdin. On platforms with `fork` (Linux/macOS) the workflow executes in a forked child process; on platforms without `fork` (Windows) it executes in the current process. Either way the host reads events from stdout, so do not print non-protocol data while reporting is enabled.

## Caching

Persistent caching takes effect only when the relevant workflow, node, function source, session scope, and arguments can be represented in the cache key. A node whose source or arguments cannot be serialized is not cached. The cache is also bypassed when the cache backend is unavailable. A cache hit replays the stored node result and downstream scheduling (including the `Result` + downstream combination introduced in `dynworkflow >= 0.1.4`). The cache database is `<workspace>/.alkaid0/workflow/workflow.db`; successful agent results record their `session_id`, and `send` calls are cached by prompt hash so a re-run continues the same conversation.

## Clean history value

`clean_cache()` does not clear persistent workflow or agent cache records. It clears the selected node's in-memory output-argument state so that its parameters can be filled again:

```python
node.clean_cache()               # clear all cached output arguments for this node
node.clean_cache("argument_name")  # clear one output argument
```
