# Development

In a clone of this repo, run `go install ./cmd/draoi`. It puts `draoi` in the `bin` folder of `go env GOPATH`, which has to be on your `PATH`.

```
gofmt -l .
go vet ./...
go test -race -timeout 90m ./...
```

The tests use real git in temporary folders, with no network and no model. They take 15 to 20 minutes on a Mac with 18 cores, nearly all of it in `internal/engine`. Seven more run Claude Code and Codex on tiny tasks: each alone, each building with the other reviewing, each planning from an issue, and Claude Code planning and building a goal with several tasks. They use your logins and your real home folder: Draoi's cache folder and the agents' own session records. They cost money or usage, so they are skipped unless you ask for them: `DRAOI_LIVE=1 go test -count=1 -timeout 120m -run Live -v ./internal/agent/ ./cmd/draoi/`. There are no dependencies outside the Go standard library.
