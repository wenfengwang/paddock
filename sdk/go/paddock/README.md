# go.paddockai.dev/paddock

The Go server SDK of paddock: a client of the paddock API, authenticated with a deployment credential, on the types generated from the API's proto contract.

```sh
go get go.paddockai.dev/paddock
```

```go
client, err := paddock.NewClient(paddock.Options{}) // PADDOCK_CREDENTIAL, PADDOCK_BASE_URL
agent, err := client.Project(projectID).Agents.Create(ctx, paddock.CreateAgentRequest{Template: paddock.Ptr("code-maintainer")})
created, err := client.Agent(agent.ID).Sessions.Create(ctx, paddock.CreateSessionRequest{
	ExternalID: paddock.Ptr("thread_7f3"),
	Message:    &paddock.SessionMessage{Text: "CI failed on main; fix it."},
})
for u, err := range client.Session(created.Session.ID).Watch(ctx, paddock.WatchOptions{}) {
	// u.Snapshot, u.Turn, u.Item, ... then u.Kind == paddock.UpdateEnd
}
```

An agent is a directory: its instructions, skills, config and inbox functions are files, and a commit changes them.

```go
commit, err := client.Agent(agent.ID).Commits.Create(ctx, paddock.CreateCommitRequest{
	Message: paddock.Ptr("Answer in Spanish"),
	Files:   map[string]*string{"AGENTS.md": paddock.Ptr("Answer in Spanish.\n"), "inbox/old.ts": nil}, // nil deletes a file
})
```

See the [package documentation](https://pkg.go.dev/go.paddockai.dev/paddock) and [docs.paddockai.dev](https://docs.paddockai.dev).

## License

Apache License 2.0; see [LICENSE](LICENSE).
