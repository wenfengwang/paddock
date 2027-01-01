// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

var placeTypes = map[string]struct{ typ, doc string }{
	"projects": {"Projects", "the projects the credential may reach"},
	"project": {"ProjectHandle", "a project's handle: the project itself, its templates, models, model providers and sandbox providers, " +
		"the creating and listing of its agents, its sessions across agents, and its client tokens. It is local and holds no data of the project"},
	"project.agents":    {"ProjectAgents", "a project's agents: create and list. Every other operation is on an agent's handle"},
	"project.templates": {"Templates", "a project's templates and their numbered versions"},
	"project.tokens": {"Tokens", "a project's client tokens: the short-lived credentials that an app's backend gives a browser for agents of " +
		"the project, or for one session"},
	"project.models": {"Models", "the model catalog of a project: the models of the deployment's model providers and of the project's, " +
		"which every harness runs. An agent's is its project's, and any token that reaches the agent reads it"},
	"project.sessions":       {"ProjectSessions", "a project's sessions across its agents"},
	"project.modelProviders": {"ModelProviders", "a project's model providers: keys for model APIs, and the models a config names as provider/model"},
	"project.sandboxProviders": {"SandboxProviders", "the sandbox provider instances a project can use: the deployment's, from its file, and the " +
		"project's own, each a kind with its configuration and key, which an agent names as its sandboxProvider. No call returns a secret field of the configuration"},
	"agent": {"AgentHandle", "an agent's handle: the agent, and its commits, inbox, secrets, config, sandbox operations, sessions and raw log. " +
		"It is local and holds no data of the agent"},
	"agent.secrets": {"Secrets", "an agent's secrets. No call returns a value"},
	"agent.commits": {"Commits", "the commits of an agent's directory, which holds all the agent is made of. A commit that passes the checks is the " +
		"agent's live version at once, whether the agent made it or a developer"},
	"agent.definition": {"Definition", "the files of an agent's live version. They can be read while the sandbox sleeps"},
	"agent.models":     {"Models", ""},
	"agent.sessions":   {"AgentSessions", "an agent's sessions"},
	"agent.terminals":  {"Terminals", "the terminals of an agent's sandbox, by ids the client chooses: 1 to 64 of [A-Za-z0-9_-]"},
	"agent.inbox":      {"Inbox", "the inbox entries of an agent's live version, and the events each has received"},
	"session":          {"SessionHandle", "a session's handle: its management, its actions and its view. It is local and holds no data of the session"},
}

type place struct {
	root, field string
	path        string
	typ, doc    string
	methods     []placeMethod
}

type placeMethod struct {
	op          *operation
	name        string
	segments    []pathSegment
	items       protoreflect.FieldDescriptor
	paged, bare bool
}

type pathSegment struct {
	text  string
	value protoreflect.FieldDescriptor
}

var upper = regexp.MustCompile(`[A-Z]`)

func (m *model) places() ([]*place, error) {
	var out []*place
	at := map[string]*place{}
	for _, op := range m.ops {
		sdk := op.text["sdk"]
		if sdk == "" {
			continue
		}
		key, name := "", sdk
		if dot := strings.LastIndex(sdk, "."); dot > 0 {
			key, name = sdk[:dot], sdk[dot+1:]
		}
		p := at[key]
		if p == nil {
			known, ok := placeTypes[key]
			if !ok {
				return nil, fmt.Errorf("%s: placeTypes has no place for (paddock.route).sdk %s", op.method.FullName(), sdk)
			}
			p = &place{typ: known.typ, doc: known.doc}
			p.root, p.field, _ = strings.Cut(key, ".")
			p.path = "/v1/" + strings.TrimSuffix(p.root, "s") + "s"
			if p.root != "projects" {
				p.path += "/{" + p.root + "_id}"
			}
			if p.field != "" {
				p.path += "/" + p.segment()
			}
			at[key] = p
			out = append(out, p)
		}
		rest, ok := strings.CutPrefix(op.template, p.path)
		if !ok {
			return nil, fmt.Errorf("%s: (paddock.route).sdk %s is at %s, not at %s", op.method.FullName(), sdk, p.path, op.template)
		}
		p.methods = append(p.methods, newPlaceMethod(op, name, rest))
	}
	return out, nil
}

func newPlaceMethod(op *operation, name, rest string) placeMethod {
	mt := placeMethod{op: op, name: name}
	input, output := op.method.Input().Fields(), op.method.Output()
	for _, s := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' }) {
		if found := pathVar.FindStringSubmatch(s); found != nil {
			mt.segments = append(mt.segments, pathSegment{value: input.ByName(protoreflect.Name(found[1]))})
		} else {
			mt.segments = append(mt.segments, pathSegment{text: s})
		}
	}
	if i := slices.IndexFunc(each(output.Fields()), protoreflect.FieldDescriptor.IsList); i >= 0 {
		mt.items = output.Fields().Get(i)
	}
	mt.paged = strings.HasSuffix(string(output.Name()), "Page")
	mt.bare = mt.items != nil && strings.HasSuffix(string(output.Name()), "List")
	return mt
}

func (p *place) segment() string {
	return strings.ToLower(upper.ReplaceAllString(p.field, "-$0"))
}

func (mt placeMethod) doc(messageID string) string {
	doc := strings.TrimPrefix(comment(mt.op.method), string(mt.op.method.Name()))
	switch mt.retry() {
	case "message":
		doc += " Without a " + messageID + " it gets one, which its retries carry."
	case "never":
		doc += " It is sent once and never retried."
	case "delete":
		doc += " A retry's 404 after an attempt without an answer counts as done."
	}
	if mt.op.route["long"] {
		doc += " One attempt may take up to 10 minutes by default."
	}
	return doc
}

func (mt placeMethod) retry() string {
	switch {
	case mt.op.route["by_message_id"]:
		return "message"
	case mt.op.route["once"]:
		return "never"
	case mt.op.verb == "delete" && !mt.op.stored():
		return "delete"
	}
	return ""
}

func (op *operation) queryFields() (out []protoreflect.FieldDescriptor) {
	for _, fd := range each(op.method.Input().Fields()) {
		if op.body != "*" && string(fd.Name()) != op.body && !slices.Contains(op.pathFields, string(fd.Name())) {
			out = append(out, fd)
		}
	}
	return out
}
