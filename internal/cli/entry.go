package cli

import (
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/structpb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
)

func (a *app) entryCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "entry",
		Short: "Read and write the structured entries on a node",
		Long: `An entry is one JSON value on a node under a namespace and a key, such as
a vote under stead.ing/votes. Skift stores and attributes entries and
never interprets them: Ready, search and rollups ignore them.

A namespace is <prefix>/<name> after Kubernetes annotation keys: a DNS
subdomain, a slash, then up to 63 characters of letters, digits, -, _ and
., such as stead.ing/votes. skift.stead.ing is reserved. A project may
declare what a namespace means as a trait, which "skift project show"
lists.

A vote is a key in a set, so each voter sets its own key and the count is
the number of keys. Setting the value already stored changes nothing and
writes no event. An entry needs no lease. By default an agent may add a
key that does not exist yet, and change or remove only the entries it
wrote; a user may change any.`,
	}
	cmd.AddCommand(a.entrySet(), a.entryRemove(), a.entryList())
	return cmd
}

func (a *app) entrySet() *cobra.Command {
	var requestID string
	view := viewFlag{def: skiftv1.View_VIEW_REFS}
	cmd := &cobra.Command{
		Use:   "set <ref> <namespace> <key> <json|->",
		Short: "Set the value of an entry on a node",
		Long: `Set the value under a namespace and key on a node, adding the entry or
replacing it. The value is any JSON value but null, such as true, 3,
"2027-03-01" or {"source": "ui"}; - reads it from stdin. The response's
event_count is 0 when the value was already stored.`,
		Example: `  skift entry set '#7' stead.ing/votes s1 true
  skift entry set '#7' stead.ing/plan deadline '"2027-03-01"'`,
		Args: exactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := parseRef(args[0])
			if err != nil {
				return err
			}
			project, err := a.projectFor(ref)
			if err != nil {
				return err
			}
			raw, err := readBody(cmd, args[3])
			if err != nil {
				return err
			}
			value := &structpb.Value{}
			if err := value.UnmarshalJSON([]byte(raw)); err != nil {
				return usage("the value must be JSON, such as true, 3, \"text\" or {\"a\": 1}; a bare word needs quotes: '\"%s\"'", raw)
			}
			v, err := view.view()
			if err != nil {
				return err
			}
			return a.apply(cmd, &skiftv1.ApplyPatchRequest{
				RequestId: orMint(requestID),
				Project:   project,
				Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_SetEntry{SetEntry: &skiftv1.SetEntryOp{
					Node: ref.String(), Namespace: args[1], Key: args[2], Value: value,
				}}}},
				View: v,
			})
		},
	}
	requestIDFlag(cmd, &requestID)
	view.bind(cmd)
	return cmd
}

func (a *app) entryRemove() *cobra.Command {
	var requestID string
	view := viewFlag{def: skiftv1.View_VIEW_REFS}
	cmd := &cobra.Command{
		Use:   "remove <ref> <namespace> <key>",
		Short: "Remove an entry from a node",
		Long:  `Remove the entry under a namespace and key from a node. The removal is an event, and removing an entry that does not exist is refused.`,
		Args:  exactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := parseRef(args[0])
			if err != nil {
				return err
			}
			project, err := a.projectFor(ref)
			if err != nil {
				return err
			}
			v, err := view.view()
			if err != nil {
				return err
			}
			return a.apply(cmd, &skiftv1.ApplyPatchRequest{
				RequestId: orMint(requestID),
				Project:   project,
				Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_RemoveEntry{RemoveEntry: &skiftv1.RemoveEntryOp{
					Node: ref.String(), Namespace: args[1], Key: args[2],
				}}}},
				View: v,
			})
		},
	}
	requestIDFlag(cmd, &requestID)
	view.bind(cmd)
	return cmd
}

func (a *app) entryList() *cobra.Command {
	var namespace string
	var page pageFlags
	cmd := &cobra.Command{
		Use:   "list <ref>",
		Short: "List the entries on a node",
		Long:  `List the entries on a node in namespace and key order, of one namespace with --namespace. "skift node show" carries only a count per namespace.`,
		Args:  exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, ref, err := a.nodeArg(args[0])
			if err != nil {
				return err
			}
			c, err := a.connect()
			if err != nil {
				return err
			}
			return send(a, cmd, func() (*skiftv1.ListEntriesResponse, error) {
				res, err := c.Graph.ListEntries(cmd.Context(), &skiftv1.ListEntriesRequest{
					Project: project, Node: ref, Namespace: namespace, PageSize: page.size, PageToken: page.token,
				})
				return unwrap(res, err)
			})
		},
	}
	cmd.Flags().StringVar(&namespace, "namespace", "", "only entries in this namespace, such as stead.ing/votes")
	page.bind(cmd)
	return cmd
}
