// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"slices"

	"go.paddockai.dev/paddock"
)

var projectCommands = []command{
	cmd("projects list [--json]", "Lists the projects the credential reaches; * marks the default.",
		func(c *call) ([]listedProject, error) {
			projects, err := c.reached()
			return listed(projects, c.using.fileProject), err
		}, showProjects),
	{"projects use PROJECT", "Sets the default project of the client credentials, after checking that the credential reaches it.", offline, useProject},
	cmd("projects get PROJECT [--json]", "",
		func(c *call) (*paddock.Project, error) { return c.Project(c.args[0]).Get(c.ctx) }, showProject),
	cmd("projects create NAME [--json]", "",
		func(c *call) (*paddock.Project, error) {
			return c.Projects.Create(c.ctx, paddock.CreateProjectRequest{Name: c.args[0]})
		}, showProject),
	cmd("projects rename PROJECT NAME [--json]", "",
		func(c *call) (*paddock.Project, error) {
			return c.Project(c.args[0]).Update(c.ctx, paddock.UpdateProjectRequest{Name: c.args[1]})
		}, showProject),
	deletes("projects delete PROJECT [--json]",
		"Deletes an empty project: one with no agents, templates, model providers or sandbox providers.\n"+
			"A project that is not empty is refused, and the kinds it still holds are printed.",
		func(c *call) error { return c.Project(c.args[0]).Delete(c.ctx) }),
}

var showProject = card(func(c *call, p *paddock.Project) [][2]string {
	return [][2]string{{"id", p.ID}, {"name", p.Name}, {"created", c.time(p.CreatedAt)}, {"updated", c.time(p.UpdatedAt)}}
})

type listedProject struct {
	paddock.Project
	Default bool `json:"default"`
}

func listed(projects []paddock.Project, def string) []listedProject {
	out := make([]listedProject, len(projects))
	for i, p := range projects {
		out[i] = listedProject{p, p.ID == def}
	}
	return out
}

var showProjects = list("No projects.", "\tPROJECT\tNAME\tCREATED", func(c *call, p listedProject) []string {
	mark := ""
	if p.Default {
		mark = "*"
	}
	return []string{mark, p.ID, p.Name, c.time(p.CreatedAt)}
})

func (c *call) reached() ([]paddock.Project, error) {
	return collect(c.Projects.List(c.ctx, paddock.ListOptions{}))
}

func useProject(c *call) error {
	u, err := c.lookup()
	if u.credential.source == "env" {
		return fmt.Errorf("PADDOCK_CREDENTIAL is set, so a default project in %s would not be used; set PADDOCK_PROJECT or pass --project instead", u.path)
	}
	if err != nil {
		return err
	}
	if c.client, err = c.clientOf(u); err != nil {
		return err
	}
	projects, err := c.reached()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(projects, func(p paddock.Project) bool { return p.ID == c.args[0] })
	if i < 0 {
		return fmt.Errorf("the credential does not reach the project %s, so the default is unchanged; paddock projects list shows the projects it reaches", c.args[0])
	}
	creds, err := readCredentials(u.path, false)
	if err != nil {
		return err
	}
	creds.Project = c.args[0]
	if err := writeCredentials(u.path, creds); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Default project: %s (%s), saved to %s.\n", projects[i].ID, projects[i].Name, u.path)
	return nil
}
