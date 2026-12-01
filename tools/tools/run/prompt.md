### Tool: `run`

Use only the `run` tool for execution and timing; use `read` for file content, `edit` for file changes, `search` for code search, and `fetch` for HTTP requests.

Use `read` to inspect the built-in read-only workflow documentation at `@docs/run/workflow`; it cannot be edited.

Workflow usage:
- When a task requires starting subagents and running at least two of them concurrently, read `@docs/run/workflow` first and use the workflow instructions.
- When a task needs a more complex multi-step agent workflow, read `@docs/run/workflow` first and follow it.
- When a current goal is active, proactively read `@docs/run/workflow` and use it when the goal calls for agent orchestration.
- For a single subagent or a simple sequential task, workflow is not required unless the task otherwise meets the conditions above.


- `type` (string, required): One of `shell`, `sleep`, `wait`, `kill`, or `python`.
- `reason` (string, required): A short reason for the operation (20 words or fewer).
- `command` (string, required): The shell command for `shell`, an integer number of seconds for `sleep`, the `run_id` returned by a background run for `wait`, or complete Python source code for `python`.
- `timeout` (number, optional): For `shell` and `python`. Defaults to 60 seconds for foreground runs. Foreground values must be less than 300 seconds; a background run defaults to no timeout. A non-positive foreground value falls back to 60 seconds.
- `sandbox` (boolean, optional): For `shell` and `python`; defaults to `true`. When enabled, the command runs inside the OS sandbox: the whole filesystem is read-only, and only the workspace, the system temporary directory, the Python venv, git repositories (`.git`), and a few tool/shell state directories are writable. The sandboxed command cannot read the alkaid0 config/log directory, and `<workspace>/.alkaid0` is listable but not readable or writable (except the writable `.alkaid0/temp` and the read-only `.alkaid0/skills` and `.alkaid0/images`). Set it to `false` only when the command genuinely needs to touch paths outside those.
- `background` (boolean, optional): For `shell` and `python`; defaults to `false`. When true, return immediately with a `run_id` and update its temporary result while the command runs.

#### Types

- `shell`: Execute the command in the configured shell and workspace. Use the smallest command that directly verifies or performs the requested execution.
- `python`: Execute Python code in the global IPython virtual environment. The `command` parameter contains complete Python source code (not a file path), passed as the `-c` argument to the venv Python interpreter—no temporary script file is created and stdin is not used. Before execution, the runtime injects the global Python variable `model`, whose string value is the current model ID. Use this variable as the `model` argument when calling the built-in OpenAI-compatible proxy, for example `client.chat.completions.create(model=model, ...)`; the OpenAI SDK does not infer the model from `OPENAI_MODEL_ID` automatically. Every Python execution receives fresh `OPENAI_API_KEY`, `OPENAI_BASE_URL`, and `OPENAI_MODEL_ID` environment variables for the built-in proxy, regardless of whether the code imports `openai`. The temporary key is destroyed when execution finishes, including failures, cancellation, and background completion.
- `sleep`: Wait for `command` seconds without executing a process. The maximum is 3600 seconds. Use it only when a real time delay is required, not to guess whether another task has finished.
- `wait`: Block until the background job identified by `command` finishes. The returned result identifies the same temporary output path; it does not start the job again.
- `kill`: Terminate the background job identified by `command` (its `run_id`). The whole process tree is terminated, including processes the shell started (for example a dev server or a watcher spawned by the command), so a job that keeps running after its shell exits still stops. The job ends in the `killed` state and its terminal content is finalized with the output produced so far.

#### Background jobs

Set `background: true` for a command that may outlive the current request. Interactive shell commands that remain blocked for 10 seconds are automatically promoted to background and return a `run_id`/`@temp` path. Use `wait` when you need a definitive completion or failure result; use `read` to inspect progress without waiting — the temporary object is refreshed with the command's live output while it runs (about twice per second), so partial results are visible before it finishes. Do not infer completion from elapsed time or repeat the same command. Background jobs may continue after the session stops and are governed by their timeout and process lifecycle. Stop a job that is no longer needed with `kill` (or the terminal stop control) instead of starting another one. Temporary objects (`@temp/run/<n>`) keep at most the last 64 KiB of content; when the truncation hint says the full output is stored, copy the object into the workspace with `file` and `read` that file instead of re-running the command. A workflow run (Python importing dynworkflow) refreshes its temporary object with a rendered node view — mermaid edges, per-node status boxes, indented node logs and `Result:` values — followed by the raw output after a `----- raw output -----` separator; read that view to follow workflow progress.

#### Safety and scope

- Do not use `run` as a substitute for a dedicated tool.
- Review commands before execution. Avoid destructive or externally visible commands unless the user has authorized them; do not expose credentials in commands or output.
- Commands default to the OS sandbox. Writing outside the writable whitelist fails; do not work around sandbox denials by disabling the sandbox unless the user asked for it. `sandbox: false` runs on the host with full access — treat it as an explicitly privileged action.
- Treat stdout, stderr, exit status, and temporary output as evidence. A successful tool call does not imply the command itself succeeded; inspect the result and run follow-up verification when needed.

#### Quick examples

- Foreground command: `{"type":"shell","reason":"run package tests","command":"go test ./..."}`
- Python with OpenAI: `{"type":"python","reason":"generate code summary","command":"from openai import OpenAI\nimport os\nclient = OpenAI()\nprint(client.models.list())"}`
- Python without OpenAI: `{"type":"python","reason":"calculate stats","command":"import statistics\ndata=[1,2,3,4,5]\nprint(statistics.mean(data))"}`
- Delayed check: `{"type":"sleep","reason":"wait before retry","command":"5"}`
- Definitive background wait: `{"type":"wait","reason":"await build completion","command":"@temp/run/1"}` (use the `run_id` returned by the background run; it is the same ID as the terminal ID)
- Background server: `{"type":"shell","reason":"start development server","command":"go run .","background":true}`
- Stop a background run: `{"type":"kill","reason":"stop the development server","command":"@temp/run/3"}` (pass the `run_id` returned by the background run)
