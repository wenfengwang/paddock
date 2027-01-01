// SPDX-License-Identifier: Apache-2.0

// Package paddock is the Go server SDK of paddock: a client of the paddock
// API, authenticated with a deployment credential.
//
// The client is shaped like the resources: a project's templates, models,
// providers and agents are reached from client.Project(id); an agent's
// commits, inbox, secrets, config, files, terminals, exec and sessions from
// client.Agent(id); a session's actions and view from client.Session(id).
// A handle is local: making one sends no request.
//
//	client, err := paddock.NewClient(paddock.Options{}) // PADDOCK_CREDENTIAL, PADDOCK_BASE_URL
//	agent, err := client.Project(projectID).Agents.Create(ctx, paddock.CreateAgentRequest{Template: paddock.Ptr("code-maintainer")})
//	created, err := client.Agent(agent.ID).Sessions.Create(ctx, paddock.CreateSessionRequest{
//		ExternalID: paddock.Ptr("thread_7f3"),
//		Message:    &paddock.SessionMessage{Text: "CI failed on main; fix it."},
//	})
//	for u, err := range client.Session(created.Session.ID).Watch(ctx, paddock.WatchOptions{}) { ... }
//
// An agent is a directory: its instructions, skills, config and inbox
// functions are files, and a commit changes them, the agent's own or
// Commits.Create. A commit that fails a check is an *APIError whose Message
// says what is wrong and in which file.
//
// The request, response, resource and view types are generated from the
// API's proto contract (types_gen.go). A union keeps a kind this version
// does not know in its Unknown field.
//
// Every operation takes a context first; cancelling it ends the call, a
// watch or a stream. Lists return one page (ListPage) or an iter.Seq2 over
// every item (List); Collect reads such a list into one slice. A response
// outside 2xx is an *APIError; a request that got no response is a
// *ConnectionError, and an attempt that timed out is one for which
// errors.Is(err, context.DeadlineExceeded) holds.
//
// A request is retried, with backoff and the server's Retry-After, after a
// connection error or an error the server marks retryable, or a 5xx that
// carries no error body of the API, at most
// MaxRetries times. The SDK retries every write except creating a client
// token and an exec; when retrying across processes, pass the same
// MessageID for message writes and the same idempotency key
// (WithIdempotencyKey) for other writes. The message writes, a send, a
// stop, a compact, an answer and a session's create with a message, mint a
// MessageID when none is given and take no idempotency key;
// MessageIDFrom derives a MessageID from the app's own id. Every other
// write carries an Idempotency-Key, one per call, so a retry replays the
// first answer. A delete with no receipt counts a retry's 404 after an
// unanswered attempt as done.
package paddock
