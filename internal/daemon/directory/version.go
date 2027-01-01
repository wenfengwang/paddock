// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"fmt"
	"os"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type Version struct {
	Commit       string
	Message      string
	Dir          string
	Config       *corev1.Config
	Instructions string
	Setup        string
}

type InUse struct {
	Live  *Version
	Good  *Version
	Frame *linkv1.AgentLive
}

func readVersion(v *linkv1.Version, dir string) (*Version, error) {
	tree, err := agentdir.Dir(dir)
	if err != nil {
		return nil, err
	}
	d := v.GetDefinition()
	out := &Version{Commit: v.GetCommit(), Message: v.GetMessage(), Dir: dir, Config: &corev1.Config{}, Setup: d.GetSetup()}
	proto.Merge(out.Config, d.GetConfig())
	for _, s := range out.Config.GetSkills() {
		if s.Files, err = agentdir.SkillFiles(tree, d.GetSkillPaths()[s.GetName()]); err != nil {
			return nil, fmt.Errorf("the skill %s: %w", s.GetName(), err)
		}
	}
	if d.GetInstructions() == "" {
		return out, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	b, err := root.ReadFile(d.GetInstructions())
	if err != nil {
		return nil, fmt.Errorf("the instructions: %w", err)
	}
	out.Instructions = string(b)
	return out, nil
}
