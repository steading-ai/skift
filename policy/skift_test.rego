# The default policy's own suite, run by `opa test policy` from `make test`.
# Fixtures: agent A holds a lease on node 7, whose parent is node 1. Node 8
# is 7's sibling. Node 9 is a gate A filed under 7. Node 10 is a node
# somebody else created under 7.
package skift.authz_test

import data.skift.authz

agent_a := {"id": "A", "kind": "agent"}

agent_b := {"id": "B", "kind": "agent"}

user := {"id": "U", "kind": "user"}

service := {"id": "S", "kind": "service"}

lease_a := {"id": "L7", "node_id": "n7", "holder": "A"}

node1 := node("n1", null, "U", [])

node7 := node("n7", "n1", "U", [{"id": "n1", "created_by": "U"}])

node8 := node("n8", "n1", "U", [{"id": "n1", "created_by": "U"}])

node9 := object.union(node("n9", "n7", "A", node7.lineage), {"assignee_kind": "user"})

node10 := node("n10", "n7", "B", node7.lineage)

# A node in another project, created by a user.
other_project := object.union(node("x1", null, "U", []), {"project_id": "p2"})

node(id, parent, creator, ancestors) := {
	"id": id,
	"project_id": "p1",
	"parent_id": parent,
	"kind": "task",
	"status": "open",
	"assignee_kind": null,
	"assignee": null,
	"created_by": creator,
	"lineage": array.concat([{"id": id, "created_by": creator}], ancestors),
}

# A node the principal creates under parent, as the proposed post-state.
created(id, parent, creator) := node(id, parent.id, creator, parent.lineage)

edge(from, to) := {"from": from, "to": to, "kind": "blocks"}

patch(principal, action, before, after, lease) := {
	"principal": principal,
	"action": action,
	"resource": before,
	"after": after,
	"lease": lease,
}

node_op(principal, action, before, after, lease) := patch(principal, action, {"node": before}, {"node": after}, lease)

add_edge(principal, e, lease) := patch(principal, "add_edge", {"edge": e}, {"edge": e}, lease)

remove_edge(principal, e, lease) := patch(principal, "remove_edge", {"edge": e}, null, lease)

# A lease holder may mutate its own node and the children it creates.

test_holder_updates_own_node if {
	authz.allow with input as node_op(agent_a, "update_node", node7, node7, lease_a)
}

test_holder_creates_child_under_own_node if {
	authz.allow with input as node_op(agent_a, "create_node", null, created("n11", node7, "A"), lease_a)
}

test_holder_updates_child_it_created if {
	child := created("n11", node7, "A")
	authz.allow with input as node_op(agent_a, "update_node", child, child, lease_a)
}

test_holder_updates_grandchild_it_created if {
	grandchild := created("n12", created("n11", node7, "A"), "A")
	authz.allow with input as node_op(agent_a, "update_node", grandchild, grandchild, lease_a)
}

test_holder_attaches_to_own_node_only if {
	authz.allow with input as node_op(agent_a, "attach_artifact", node7, node7, lease_a)
	authz.allow with input as node_op(user, "attach_artifact", node8, node8, null)
	not authz.allow with input as node_op(agent_a, "attach_artifact", node8, node8, lease_a)
	not authz.allow with input as node_op(agent_a, "attach_artifact", node7, node7, null)
}

test_holder_cannot_edit_sibling if {
	not authz.allow with input as node_op(agent_a, "update_node", node8, node8, lease_a)
}

test_holder_cannot_edit_parent if {
	not authz.allow with input as node_op(agent_a, "update_node", node1, node1, lease_a)
}

test_holder_cannot_edit_descendant_created_by_another if {
	not authz.allow with input as node_op(agent_a, "update_node", node10, node10, lease_a)
}

test_holder_cannot_edit_below_descendant_created_by_another if {
	below := created("n13", node10, "A")
	not authz.allow with input as node_op(agent_a, "update_node", below, below, lease_a)
}

# Filing is not mutation: an agent creates a root node, or a node under a
# lineage it created itself, with no lease. Mutating what it filed needs one.

test_agent_files_root_node_without_lease if {
	authz.allow with input as node_op(agent_a, "create_node", null, node("n11", null, "A", []), null)
}

test_agent_files_under_lineage_it_created if {
	root := node("n11", null, "A", [])
	authz.allow with input as node_op(agent_a, "create_node", null, created("n12", root, "A"), null)
}

test_agent_cannot_file_under_another_principals_node if {
	not authz.allow with input as node_op(agent_a, "create_node", null, created("n12", node7, "A"), null)
}

test_agent_blocks_filed_node_on_anything_without_lease if {
	root := node("n11", null, "A", [])
	authz.allow with input as add_edge(agent_a, edge(node8, root), null)
	authz.allow with input as remove_edge(agent_a, edge(node8, root), null)
}

test_agent_cannot_block_another_principals_node_by_filing if {
	root := node("n11", null, "A", [])
	not authz.allow with input as add_edge(agent_a, edge(root, node7), null)
}

test_filing_grants_no_mutation if {
	root := node("n11", null, "A", [])
	not authz.allow with input as node_op(agent_a, "update_node", root, root, null)
}

test_agent_without_lease_cannot_mutate if {
	not authz.allow with input as node_op(agent_a, "update_node", node7, node7, null)
}

test_another_principals_lease_grants_nothing if {
	not authz.allow with input as node_op(agent_b, "update_node", node7, node7, lease_a)
}

test_holder_cannot_move_own_node_out_from_under_lease if {
	moved := node("n11", "n8", "A", node8.lineage)
	not authz.allow with input as node_op(agent_a, "update_node", created("n11", node7, "A"), moved, lease_a)
}

# Edges.

test_holder_blocks_own_node_on_anything if {
	authz.allow with input as add_edge(agent_a, edge(node8, node7), lease_a)
}

test_holder_blocks_own_node_on_node_it_created if {
	authz.allow with input as add_edge(agent_a, edge(created("n11", node7, "A"), node7), lease_a)
}

test_edge_out_of_own_node_needs_link_on_target if {
	not authz.allow with input as add_edge(agent_a, edge(node7, node8), lease_a)
	authz.allow with input as add_edge(agent_a, edge(node7, created("n11", node7, "A")), lease_a)
}

test_holder_cannot_link_two_foreign_nodes if {
	not authz.allow with input as add_edge(agent_a, edge(node8, node1), lease_a)
}

test_cross_project_edge_needs_write_on_source_and_link_on_target if {
	authz.allow with input as add_edge(user, edge(other_project, node7), null)
	not authz.allow with input as add_edge(agent_a, edge(other_project, node7), lease_a)
	not authz.allow with input as add_edge(agent_a, edge(node7, other_project), lease_a)
}

test_holder_removes_edge_into_own_node if {
	authz.allow with input as remove_edge(agent_a, edge(node8, node7), lease_a)
}

test_holder_cannot_remove_edge_into_sibling if {
	not authz.allow with input as remove_edge(agent_a, edge(node7, node8), lease_a)
}

# Gates.

test_only_a_user_completes_a_gate if {
	authz.allow with input as node_op(user, "complete_node", node9, object.union(node9, {"status": "done"}), null)
	not authz.allow with input as node_op(agent_b, "complete_node", node9, object.union(node9, {"status": "done"}), {"id": "L9", "node_id": "n9", "holder": "B"})
	not authz.allow with input as node_op(service, "complete_node", node9, object.union(node9, {"status": "done"}), null)
}

test_filer_cannot_drop_or_complete_its_gate if {
	not authz.allow with input as node_op(agent_a, "drop_node", node9, object.union(node9, {"status": "dropped"}), lease_a)
	not authz.allow with input as node_op(agent_a, "complete_node", node9, object.union(node9, {"status": "done"}), lease_a)
}

test_filer_cannot_reassign_or_reclassify_its_gate if {
	not authz.allow with input as node_op(agent_a, "update_node", node9, object.union(node9, {"assignee": "U"}), lease_a)
	not authz.allow with input as node_op(agent_a, "update_node", node9, object.union(node9, {"assignee_kind": "agent"}), lease_a)
	not authz.allow with input as node_op(agent_a, "update_node", node9, object.union(node9, {"kind": "chore"}), lease_a)
}

test_filer_may_still_reword_its_gate if {
	authz.allow with input as node_op(agent_a, "update_node", node9, object.union(node9, {"title": "Clearer ask"}), lease_a)
}

test_filer_cannot_unlink_its_gate if {
	not authz.allow with input as remove_edge(agent_a, edge(node9, node7), lease_a)
}

test_user_filer_disposes_of_its_own_gate if {
	gate := object.union(node("n14", "n1", "U", node1.lineage), {"assignee_kind": "user"})
	authz.allow with input as node_op(user, "drop_node", gate, object.union(gate, {"status": "dropped"}), null)
	authz.allow with input as node_op(user, "complete_node", gate, object.union(gate, {"status": "done"}), null)
	authz.allow with input as node_op(user, "update_node", gate, object.union(gate, {"assignee_kind": "agent"}), null)
	authz.allow with input as remove_edge(user, edge(gate, node7), null)
}

test_another_user_disposes_of_a_gate if {
	other := {"id": "V", "kind": "user"}
	authz.allow with input as node_op(other, "drop_node", node9, object.union(node9, {"status": "dropped"}), null)
}

test_agent_cannot_claim_a_gate if {
	not authz.allow with input as patch(agent_b, "claim_node", {"node": node9, "lease": {"id": "L9", "node_id": "n9", "holder": "B"}}, null, null)
	authz.allow with input as patch(agent_b, "claim_node", {"node": node8, "lease": {"id": "L8", "node_id": "n8", "holder": "B"}}, null, null)
}

# Every veto over a gate names the gate and the next move.

test_gate_vetoes_say_what_to_do_instead if {
	completion := authz.decision with input as node_op(agent_b, "complete_node", node9, object.union(node9, {"status": "done"}), {"id": "L9", "node_id": "n9", "holder": "B"})
	"only a user may complete gate n9: a person completes it; comment your recommendation on it and release your lease with reason gate" in completion.reasons

	dropped := authz.decision with input as node_op(agent_a, "drop_node", node9, object.union(node9, {"status": "dropped"}), lease_a)
	"the principal that filed gate n9 may not drop it: a person decides it; comment what you found on it and release your lease with reason gate" in dropped.reasons

	reclassified := authz.decision with input as node_op(agent_a, "update_node", node9, object.union(node9, {"assignee_kind": "agent"}), lease_a)
	"the principal that filed gate n9 may not change its assignee_kind: that would take the gate away from the person it asks; comment what you need on it and release your lease with reason gate" in reclassified.reasons

	unlinked := authz.decision with input as remove_edge(agent_a, edge(node9, node7), lease_a)
	"the principal that filed gate n9 may not unlink it: your work waits on it until a person completes it; comment what you need on it and release your lease with reason gate" in unlinked.reasons

	claimed := authz.decision with input as patch(agent_b, "claim_node", {"node": node9, "lease": {"id": "L9", "node_id": "n9", "holder": "B"}}, null, null)
	"an agent may not claim gate n9: a person performs it; do the preparation in a node of your own that the gate depends on, and leave the gate ready for a person" in claimed.reasons
}

# Leases.

test_holder_renews_and_releases_its_lease if {
	authz.allow with input as patch(agent_a, "heartbeat_lease", {"node": node7, "lease": lease_a}, null, lease_a)
	authz.allow with input as patch(agent_a, "release_lease", {"node": node7, "lease": lease_a}, null, lease_a)
	not authz.allow with input as patch(agent_b, "release_lease", {"node": node7, "lease": lease_a}, null, lease_a)
}

test_expiry_runs_under_any_principal if {
	authz.allow with input as patch(service, "expire_lease", {"node": node7, "lease": lease_a}, null, null)
	authz.allow with input as patch(agent_b, "expire_lease", {"node": node7, "lease": lease_a}, null, null)
}

test_service_principal_does_not_edit_the_graph if {
	not authz.allow with input as node_op(service, "update_node", node7, node7, null)
	not authz.allow with input as patch(service, "claim_node", {"node": node8, "lease": {"id": "L8", "node_id": "n8", "holder": "S"}}, null, null)
}

# Comments. A comment travels with the node it is on, which stands the same
# before and after.

comment(id, node_id, author) := {
	"id": id,
	"node_id": node_id,
	"author": author,
	"in_reply_to": null,
	"resolved": false,
}

comment_op(principal, action, n, before, after, lease) := patch(
	principal,
	action,
	{"node": n, "comment": before},
	{"node": n, "comment": after},
	lease,
)

test_user_comments_anywhere if {
	c := comment("c1", "n8", "U")
	authz.allow with input as comment_op(user, "add_comment", node8, null, c, null)
	authz.allow with input as comment_op(user, "edit_comment", node8, c, c, null)
	authz.allow with input as comment_op(user, "resolve_comment", node8, c, object.union(c, {"resolved": true}), null)
}

test_holder_comments_on_its_own_node if {
	c := comment("c7", "n7", "A")
	authz.allow with input as comment_op(agent_a, "add_comment", node7, null, c, lease_a)
	authz.allow with input as comment_op(agent_a, "edit_comment", node7, c, c, lease_a)
	authz.allow with input as comment_op(agent_a, "resolve_comment", node7, c, object.union(c, {"resolved": true}), lease_a)
	authz.allow with input as comment_op(agent_a, "add_comment", node9, null, comment("c9", "n9", "A"), lease_a)
}

test_holder_does_not_comment_elsewhere if {
	not authz.allow with input as comment_op(agent_a, "add_comment", node8, null, comment("c8", "n8", "A"), lease_a)
	not authz.allow with input as comment_op(agent_a, "add_comment", node10, null, comment("c10", "n10", "A"), lease_a)
	not authz.allow with input as comment_op(agent_a, "add_comment", node7, null, comment("c7", "n7", "A"), null)
	not authz.allow with input as comment_op(service, "add_comment", node7, null, comment("c7", "n7", "S"), null)
}

test_only_the_author_edits_a_comment if {
	c := comment("c7", "n7", "B")
	not authz.allow with input as comment_op(agent_a, "edit_comment", node7, c, c, lease_a)
	not authz.allow with input as comment_op(user, "edit_comment", node7, c, c, null)
	authz.allow with input as comment_op(user, "resolve_comment", node7, c, object.union(c, {"resolved": true}), null)
	authz.allow with input as comment_op(agent_a, "resolve_comment", node7, c, object.union(c, {"resolved": true}), lease_a)
	d := authz.decision with input as comment_op(user, "edit_comment", node7, c, c, null)
	"only the author of comment c7 may edit it" in d.reasons
}

# The decision.

test_unknown_action_is_denied if {
	not authz.allow with input as node_op(user, "annihilate_node", node7, node7, null)
}

test_decision_carries_reasons if {
	d := authz.decision with input as node_op(agent_a, "drop_node", node9, object.union(node9, {"status": "dropped"}), lease_a)
	d.allow == false
	"the principal that filed gate n9 may not drop it: a person decides it; comment what you found on it and release your lease with reason gate" in d.reasons
	allowed := authz.decision with input as node_op(agent_a, "update_node", node7, node7, lease_a)
	allowed == {"allow": true, "reasons": set()}
}

# Usage. A usage record travels with the node it is on, which stands the
# same before and after.

usage(node_id, lease_id, principal, kind) := {
	"node_id": node_id,
	"lease_id": lease_id,
	"principal": principal,
	"kind": kind,
}

usage_op(principal, action, n, u, lease) := patch(
	principal,
	action,
	{"node": n},
	{"node": n, "usage": u},
	lease,
)

test_user_records_usage_anywhere if {
	authz.allow with input as usage_op(user, "estimate_node", node8, usage("n8", null, "U", "estimate"), null)
	authz.allow with input as usage_op(user, "report_usage", node7, usage("n7", "L7", "U", "actual"), lease_a)
}

test_holder_records_usage_on_its_own_node if {
	authz.allow with input as usage_op(agent_a, "report_usage", node7, usage("n7", "L7", "A", "actual"), lease_a)
	authz.allow with input as usage_op(agent_a, "estimate_node", node7, usage("n7", null, "A", "estimate"), lease_a)
	authz.allow with input as usage_op(agent_a, "estimate_node", node9, usage("n9", null, "A", "estimate"), lease_a)
}

test_holder_does_not_record_usage_elsewhere if {
	not authz.allow with input as usage_op(agent_a, "estimate_node", node8, usage("n8", null, "A", "estimate"), lease_a)
	not authz.allow with input as usage_op(agent_a, "estimate_node", node10, usage("n10", null, "A", "estimate"), lease_a)
	not authz.allow with input as usage_op(agent_a, "report_usage", node7, usage("n7", "L7", "A", "actual"), null)
	not authz.allow with input as usage_op(service, "report_usage", node7, usage("n7", "L7", "S", "actual"), null)
}

search_op(principal, node) := {"principal": principal, "action": "search", "resource": {"node": node}}

test_everyone_searches_the_organization if {
	authz.allow with input as search_op(user, node8)
	authz.allow with input as search_op(agent_a, node8)
	authz.allow with input as search_op(agent_b, node10)
	authz.allow with input as search_op(service, other_project)
}

watch_op(principal, node) := {"principal": principal, "action": "watch", "resource": {"node": node}}

test_everyone_watches_the_organization if {
	authz.allow with input as watch_op(user, node8)
	authz.allow with input as watch_op(agent_a, node8)
	authz.allow with input as watch_op(agent_b, node10)
	authz.allow with input as watch_op(service, other_project)
	authz.allow with input as {"principal": agent_a, "action": "watch"}
}

# Projects

test_user_creates_updates_and_archives_projects if {
	authz.allow with input as {"principal": user, "action": "create_project"}
	authz.allow with input as {"principal": user, "action": "update_project"}
	authz.allow with input as {"principal": user, "action": "archive_project"}
}

test_agent_creates_but_does_not_update_or_archive_projects if {
	authz.allow with input as {"principal": agent_a, "action": "create_project"}
	not authz.allow with input as {"principal": agent_a, "action": "update_project"}
	not authz.allow with input as {"principal": agent_a, "action": "archive_project"}
}

test_service_touches_no_project if {
	not authz.allow with input as {"principal": service, "action": "create_project"}
	not authz.allow with input as {"principal": service, "action": "archive_project"}
}

# Holds

test_user_parks_and_releases_work if {
	authz.allow with input as {"principal": user, "action": "hold_node"}
	authz.allow with input as {"principal": user, "action": "unhold_node"}
	authz.allow with input as {"principal": user, "action": "hold_project"}
	authz.allow with input as {"principal": user, "action": "unhold_project"}
}

test_agent_parks_nothing if {
	not authz.allow with input as {"principal": agent_a, "action": "hold_node"}
	not authz.allow with input as {"principal": agent_a, "action": "unhold_node"}
	not authz.allow with input as {"principal": agent_a, "action": "hold_project"}
	not authz.allow with input as {"principal": agent_a, "action": "unhold_project"}
	not authz.allow with input as {"principal": service, "action": "hold_node"}
}

test_hold_refusal_names_the_next_move if {
	decision := authz.decision with input as {"principal": agent_a, "action": "hold_node"}
	some reason in decision.reasons
	contains(reason, "no rule permits agent hold_node")
	some hint in decision.reasons
	contains(hint, "comment")
}

# Workers. An orchestrator holds every permission an agent holds and is
# refused everything an agent is, so each case runs as both, under one id.
# Reporting usage is the one difference, and the ReportUsage RPC makes it
# rather than this policy.

workers := {"agent", "orchestrator"}

as_kind(op, id, kind) := object.union(op, {"principal": {"id": id, "kind": kind}})

# What the owner of lease L7 may do, A being a worker of either kind.
worker_may := {
	"claim work": patch(null, "claim_node", {"node": node8, "lease": {"id": "L8", "node_id": "n8", "holder": "A"}}, null, null),
	"change its node": node_op(null, "update_node", node7, node7, lease_a),
	"complete its node": node_op(null, "complete_node", node7, object.union(node7, {"status": "done"}), lease_a),
	"attach to its node": node_op(null, "attach_artifact", node7, node7, lease_a),
	"file a node": node_op(null, "create_node", null, node("n11", null, "A", []), null),
	"file a gate": node_op(null, "create_node", null, object.union(node("n11", null, "A", []), {"assignee_kind": "user"}), null),
	"file under its node": node_op(null, "create_node", null, created("n11", node7, "A"), lease_a),
	"block its node on a gate": add_edge(null, edge(node9, node7), lease_a),
	"block its node on work somebody else filed": add_edge(null, edge(node8, node7), lease_a),
	"link what it filed": add_edge(null, edge(node7, created("n11", node7, "A")), lease_a),
	"unblock its node": remove_edge(null, edge(node8, node7), lease_a),
	"block a filed node": add_edge(null, edge(node8, node("n11", null, "A", [])), null),
	"unblock a filed node": remove_edge(null, edge(node8, node("n11", null, "A", [])), null),
	"comment on its node": comment_op(null, "add_comment", node7, null, comment("c7", "n7", "A"), lease_a),
	"estimate its node": usage_op(null, "estimate_node", node7, usage("n7", null, "A", "estimate"), lease_a),
	"renew its lease": patch(null, "heartbeat_lease", {"node": node7, "lease": lease_a}, null, lease_a),
	"release its lease": patch(null, "release_lease", {"node": node7, "lease": lease_a}, null, lease_a),
	"open a project": {"action": "create_project"},
	"search": {"action": "search"},
}

# What only a user may do.
only_a_user_may := {
	"claim a gate": patch(null, "claim_node", {"node": node9, "lease": {"id": "L9", "node_id": "n9", "holder": "A"}}, null, null),
	"complete a gate": node_op(null, "complete_node", node9, object.union(node9, {"status": "done"}), lease_a),
	"drop a gate": node_op(null, "drop_node", node9, object.union(node9, {"status": "dropped"}), lease_a),
	"reassign a gate": node_op(null, "update_node", node9, object.union(node9, {"assignee": "A"}), lease_a),
	"turn a gate into work": node_op(null, "update_node", node9, object.union(node9, {"assignee_kind": "agent"}), lease_a),
	"reclassify a gate": node_op(null, "update_node", node9, object.union(node9, {"kind": "chore"}), lease_a),
	"unlink a gate": remove_edge(null, edge(node9, node7), lease_a),
	"hold a node": {"action": "hold_node"},
	"release a held node": {"action": "unhold_node"},
	"hold a project": {"action": "hold_project"},
	"release a held project": {"action": "unhold_project"},
	"change a project": {"action": "update_project"},
	"archive a project": {"action": "archive_project"},
	"change a node with no lease": node_op(null, "update_node", node8, node8, null),
}

test_every_worker_holds_the_same_permissions if {
	every kind in workers {
		refused := {name | some name, op in worker_may; not authz.allow with input as as_kind(op, "A", kind)}
		refused == set()
	}
}

test_every_worker_is_refused_what_only_a_user_may_do if {
	every kind in workers {
		allowed := {name | some name, op in only_a_user_may; authz.allow with input as as_kind(op, "A", kind)}
		allowed == set()
	}
	refused := {name | some name, op in only_a_user_may; not authz.allow with input as as_kind(op, "U", "user")}
	refused == set()
}

test_refusals_name_the_kind_they_refuse if {
	claimed := authz.decision with input as as_kind(only_a_user_may["claim a gate"], "A", "orchestrator")
	"an orchestrator may not claim gate n9: a person performs it; do the preparation in a node of your own that the gate depends on, and leave the gate ready for a person" in claimed.reasons
	held := authz.decision with input as as_kind(only_a_user_may["hold a node"], "A", "orchestrator")
	"no rule permits orchestrator hold_node" in held.reasons
}
