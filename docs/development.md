# Development

In a clone of this repo, run `go install ./cmd/draoi`. It puts `draoi` in the `bin` folder of `go env GOPATH`, which has to be on your `PATH`.

```
gofmt -l .
go vet ./...
go test -race -timeout 90m ./...
```

The tests use real git in temporary folders, with no network and no model. They take 15 to 20 minutes on a Mac with 18 cores, nearly all of it in `internal/engine`. Seven more run Claude Code and Codex on tiny tasks: each alone, each building with the other reviewing, each planning from an issue, and Claude Code planning and building a goal with several tasks. They use your logins and your real home folder: Draoi's cache folder and the agents' own session records. They cost money or usage, so they are skipped unless you ask for them: `DRAOI_LIVE=1 go test -count=1 -timeout 120m -run Live -v ./internal/agent/ ./cmd/draoi/`. The tests of `measure/` that need Docker and the network are skipped too. They cost nothing, and build an image of about 600 MB: `DRAOI_MEASURE_DOCKER=1 go test -count=1 -v ./measure/`. There are no dependencies outside the Go standard library.

## Releases

Change `version=` in the install commands of the README, and push that to `main`. Then tag that commit with a version such as `v1.2.3`, or `v1.2.3-rc.1` for a trial, and push the tag. GitHub runs the tests, builds for macOS and Linux, tries the builds, and publishes them only if all of that worked. Never move a tag that was pushed: Go keeps the first version it fetched under that name. Take the next number.
