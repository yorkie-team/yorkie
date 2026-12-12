/*
 * Copyright 2026 The Yorkie Authors. All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package document

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	gotime "time"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"

	"github.com/yorkie-team/yorkie/admin"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/cmd/yorkie/config"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
)

// changesFlags holds the flags of the changes command.
type changesFlags struct {
	clientKeys  []string
	actors      []string
	previousSeq int64
	pageSize    int32
	isForward   bool
	epoch       int64
}

func newChangesCommand() *cobra.Command {
	flags := &changesFlags{}
	cmd := &cobra.Command{
		Use:   "changes [project name] [document key]",
		Short: "List the changes of a document, filtered by actor or client key",
		Long: `List the metadata of a document's changes without their operations.

Changes can be filtered by client key (--client-key) or actor ID (--actor);
a change matches when it was made by any of the given actors or clients.
A client key identifies whoever activated a client with it, not a person.
Use --epoch with the epoch of an earlier page to fail when the document has
been compacted since, and page with --previous-seq set to the printed next seq.`,
		Example: `  yorkie document changes my-project my-doc --client-key agent:summarizer \
    --previous-seq 120 --forward --epoch 3`,
		PreRunE: config.Preload,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 2 {
				return errors.New("project name and document key are required")
			}

			opts, err := flags.toOptions(cmd.Flags().Changed("epoch"))
			if err != nil {
				return err
			}

			rpcAddr := viper.GetString("rpcAddr")
			auth, err := config.LoadAuth(rpcAddr)
			if err != nil {
				return err
			}

			cli, err := admin.Dial(rpcAddr, admin.WithToken(auth.Token), admin.WithInsecure(auth.Insecure))
			if err != nil {
				return err
			}
			defer func() {
				cli.Close()
			}()

			ctx := context.Background()
			page, err := cli.ListChangeDigests(ctx, args[0], key.Key(args[1]), opts)
			if err != nil {
				return err
			}

			return printChangeDigests(cmd, viper.GetString("output"), page)
		},
	}

	cmd.Flags().StringArrayVar(
		&flags.clientKeys,
		"client-key",
		nil,
		"Only list changes made by clients with this key (repeatable)",
	)
	cmd.Flags().StringArrayVar(
		&flags.actors,
		"actor",
		nil,
		"Only list changes made by this actor ID in hex (repeatable)",
	)
	cmd.Flags().Int64Var(
		&flags.previousSeq,
		"previous-seq",
		0,
		"The exclusive server sequence to start from (0 means the first or latest change)",
	)
	cmd.Flags().Int32Var(
		&flags.pageSize,
		"page-size",
		0,
		"The number of changes to output per page (0 uses the server default)",
	)
	cmd.Flags().BoolVar(
		&flags.isForward,
		"forward",
		false,
		"Whether to search forward or backward",
	)
	cmd.Flags().Int64Var(
		&flags.epoch,
		"epoch",
		0,
		"Fail if the document's epoch differs, i.e. it has been compacted since",
	)

	return cmd
}

// toOptions converts the flags to the options of ListChangeDigests. The epoch
// is sent only when epochSet is true.
func (f *changesFlags) toOptions(epochSet bool) (admin.ListChangeDigestsOptions, error) {
	opts := admin.ListChangeDigestsOptions{
		PreviousSeq: f.previousSeq,
		PageSize:    f.pageSize,
		IsForward:   f.isForward,
		ClientKeys:  f.clientKeys,
	}

	for _, hexID := range f.actors {
		actorID, err := time.ActorIDFromHex(hexID)
		if err != nil {
			return admin.ListChangeDigestsOptions{}, fmt.Errorf("invalid --actor %q: %w", hexID, err)
		}
		opts.ActorIDs = append(opts.ActorIDs, actorID)
	}

	if epochSet {
		epoch := f.epoch
		opts.ExpectedEpoch = &epoch
	}

	return opts, nil
}

// changeDigestView is the JSON and YAML form of a change digest.
type changeDigestView struct {
	ServerSeq       int64            `json:"server_seq" yaml:"server_seq"`
	ClientSeq       uint32           `json:"client_seq" yaml:"client_seq"`
	Lamport         int64            `json:"lamport" yaml:"lamport"`
	ActorID         string           `json:"actor_id" yaml:"actor_id"`
	ClientKey       string           `json:"client_key" yaml:"client_key"`
	System          bool             `json:"system" yaml:"system"`
	CompactedBase   bool             `json:"compacted_base" yaml:"compacted_base"`
	Message         string           `json:"message" yaml:"message"`
	CreatedAt       gotime.Time      `json:"created_at" yaml:"created_at"`
	OperationCounts map[string]int32 `json:"operation_counts" yaml:"operation_counts"`
}

// historyRangeView is the JSON and YAML form of a history range.
type historyRangeView struct {
	Epoch       int64       `json:"epoch" yaml:"epoch"`
	LastSeq     int64       `json:"last_seq" yaml:"last_seq"`
	CompactedAt gotime.Time `json:"compacted_at" yaml:"compacted_at"`
}

// changeDigestPageView is the JSON and YAML form of a change digest page.
type changeDigestPageView struct {
	Digests []changeDigestView `json:"digests" yaml:"digests"`
	History historyRangeView   `json:"history" yaml:"history"`
	NextSeq int64              `json:"next_seq" yaml:"next_seq"`
}

func newChangeDigestPageView(page *admin.ChangeDigestPage) changeDigestPageView {
	view := changeDigestPageView{
		Digests: make([]changeDigestView, 0, len(page.Digests)),
		History: historyRangeView{
			Epoch:       page.History.Epoch,
			LastSeq:     page.History.LastSeq,
			CompactedAt: page.History.CompactedAt,
		},
		NextSeq: page.NextSeq,
	}
	for _, digest := range page.Digests {
		view.Digests = append(view.Digests, changeDigestView{
			ServerSeq:       digest.ServerSeq,
			ClientSeq:       digest.ClientSeq,
			Lamport:         digest.Lamport,
			ActorID:         digest.ActorID.String(),
			ClientKey:       digest.ClientKey,
			System:          digest.System,
			CompactedBase:   digest.CompactedBase,
			Message:         digest.Message,
			CreatedAt:       digest.CreatedAt,
			OperationCounts: digest.OperationCounts,
		})
	}
	return view
}

// formatClientKey returns the client key column of a digest.
func formatClientKey(digest *types.ChangeDigest) string {
	clientKey := digest.ClientKey
	if digest.System {
		clientKey = "system"
	}
	if digest.CompactedBase {
		if clientKey == "" {
			return "(compacted)"
		}
		return clientKey + " (compacted)"
	}
	return clientKey
}

// formatOperationCounts returns the counts as "type:count" pairs sorted by
// type, e.g. "edit:3 set:1".
func formatOperationCounts(counts map[string]int32) string {
	opTypes := make([]string, 0, len(counts))
	for opType := range counts {
		opTypes = append(opTypes, opType)
	}
	sort.Strings(opTypes)

	pairs := make([]string, 0, len(opTypes))
	for _, opType := range opTypes {
		pairs = append(pairs, fmt.Sprintf("%s:%d", opType, counts[opType]))
	}
	return strings.Join(pairs, " ")
}

func printChangeDigests(cmd *cobra.Command, output string, page *admin.ChangeDigestPage) error {
	switch output {
	case "":
		tw := table.NewWriter()
		tw.Style().Options.DrawBorder = false
		tw.Style().Options.SeparateColumns = false
		tw.Style().Options.SeparateFooter = false
		tw.Style().Options.SeparateHeader = false
		tw.Style().Options.SeparateRows = false
		tw.AppendHeader(table.Row{
			"SEQ",
			"ACTOR",
			"CLIENT KEY",
			"CREATED AT",
			"OPS",
			"MESSAGE",
		})
		for _, digest := range page.Digests {
			tw.AppendRow(table.Row{
				digest.ServerSeq,
				digest.ActorID.String(),
				formatClientKey(digest),
				digest.CreatedAt.UTC().Format(gotime.RFC3339),
				formatOperationCounts(digest.OperationCounts),
				digest.Message,
			})
		}
		cmd.Printf("%s\n", tw.Render())
		cmd.Printf(
			"epoch: %d, last seq: %d, next seq: %d\n",
			page.History.Epoch,
			page.History.LastSeq,
			page.NextSeq,
		)
	case "json":
		jsonOutput, err := json.MarshalIndent(newChangeDigestPageView(page), "", "  ")
		if err != nil {
			return fmt.Errorf("marshal JSON: %w", err)
		}
		cmd.Println(string(jsonOutput))
	case "yaml":
		yamlOutput, err := yaml.Marshal(newChangeDigestPageView(page))
		if err != nil {
			return fmt.Errorf("marshal YAML: %w", err)
		}
		cmd.Println(string(yamlOutput))
	default:
		return fmt.Errorf("unknown output format: %s", output)
	}

	return nil
}

func init() {
	SubCmd.AddCommand(newChangesCommand())
}
