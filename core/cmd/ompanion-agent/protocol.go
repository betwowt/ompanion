package main

// Wire types between the agent daemon and its local CLI clients: one JSON object per line over the daemon's
// socket (docs/contracts/agent.md).

// request is the first line a client sends on a connection. Control operations answer one response and end;
// attach's response is followed by frames in both directions.
type request struct {
	Op      string            `json:"op"`
	Token   string            `json:"token"`
	ID      string            `json:"id,omitempty"`
	Title   string            `json:"title,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	Program string            `json:"program,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Cols    int               `json:"cols,omitempty"`
	Rows    int               `json:"rows,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type response struct {
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

type listResult struct {
	Sessions []SessionInfo `json:"sessions"`
}

type runResult struct {
	Session SessionInfo `json:"session"`
}

type attachResult struct {
	Session SessionInfo `json:"session"`
	Replay  string      `json:"replay"`
}

// SessionInfo is a session as list and attach report it.
type SessionInfo struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Cwd         string   `json:"cwd"`
	Program     string   `json:"program"`
	Args        []string `json:"args,omitempty"`
	Alive       bool     `json:"alive"`
	CreatedAtMs int64    `json:"createdAtMs"`
	Cols        int      `json:"cols"`
	Rows        int      `json:"rows"`
	PID         int      `json:"pid"`
	ExitCode    *int     `json:"exitCode,omitempty"`
	Signal      string   `json:"signal,omitempty"`
}

// clientFrame is one line an attached client sends after its attach request.
type clientFrame struct {
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
}

// serverFrame is one line the daemon sends an attached client after its response.
type serverFrame struct {
	Type   string `json:"type"`
	Data   string `json:"data,omitempty"`
	Code   *int   `json:"code,omitempty"`
	Signal string `json:"signal,omitempty"`
	Error  string `json:"error,omitempty"`
}

// endpoint is how clients find a running daemon and authenticate to it. The token and the file's mode keep other
// local users out; a Unix socket is also 0600 in a 0700 directory.
type endpoint struct {
	Network string `json:"network"`
	Address string `json:"address"`
	Token   string `json:"token"`
	PID     int    `json:"pid"`
}
