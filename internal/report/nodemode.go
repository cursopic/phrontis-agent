package report

// Node mode (spec 035, S63): who manages a node, read only from the node's labels. Labels are checked against the
// vendors' docs on 2026-11-30:
//   - karpenter.sh/nodepool: "The name of the nodepool used to provision the node" (well-known labels table),
//     https://karpenter.sh/docs/concepts/scheduling/
//   - eks.amazonaws.com/compute-type = auto: "Identifies EKS Auto Mode managed nodes",
//     https://docs.aws.amazon.com/eks/latest/userguide/create-node-pool.html and
//     https://docs.aws.amazon.com/eks/latest/userguide/associate-workload.html
//     (the second also says Auto Mode applies karpenter.sh/nodepool to every node it provisions, so that label alone
//     cannot tell Karpenter from Auto Mode: the Auto Mode label wins when both are set)
//   - eks.amazonaws.com/nodegroup: an Amazon EKS applied label on the worker nodes of a managed node group,
//     https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html
// A node with none of them, or with labels that contradict each other, is ModeUnknown: never a guess. A managed node
// group says nothing about whether Cluster Autoscaler runs, and nothing here claims it.

// Mode is who manages a node.
type Mode string

const (
	ModeKarpenter Mode = "karpenter"
	ModeAutoMode  Mode = "eks-auto-mode"
	ModeNodeGroup Mode = "managed-node-group"
	ModeUnknown   Mode = "unknown"
)

const (
	labelKarpenterPool = "karpenter.sh/nodepool"
	labelComputeType   = "eks.amazonaws.com/compute-type"
	labelNodeGroup     = "eks.amazonaws.com/nodegroup"
	computeTypeAuto    = "auto"
)

// NodeModeLabels are the only node labels an agent sends: just enough to tell the mode, nothing else about the node.
var NodeModeLabels = []string{labelKarpenterPool, labelComputeType, labelNodeGroup}

// KeepNodeLabels returns the labels of a node that ModeOf reads, or nil when it has none.
func KeepNodeLabels(labels map[string]string) map[string]string {
	var out map[string]string
	for _, k := range NodeModeLabels {
		if v, ok := labels[k]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// ModeOf classifies one node by its labels. Auto Mode nodes carry karpenter.sh/nodepool too, so Auto Mode wins over
// Karpenter; a managed node group label together with either of the others is a contradiction, not a mode.
func ModeOf(labels map[string]string) Mode {
	_, pool := labels[labelKarpenterPool]
	auto := labels[labelComputeType] == computeTypeAuto
	_, group := labels[labelNodeGroup]
	switch {
	case group && (pool || auto):
		return ModeUnknown
	case group:
		return ModeNodeGroup
	case auto:
		return ModeAutoMode
	case pool:
		return ModeKarpenter
	}
	return ModeUnknown
}

// NodeModeLine is the nodes of one mode and what they cost per month.
type NodeModeLine struct {
	Mode    Mode
	Nodes   int
	Monthly float64
}

// BuildNodeModes groups the nodes by mode, in the order Karpenter, EKS Auto Mode, managed node group, unknown, leaving
// out a mode with no nodes. monthly gives a node's price; the lines sum to the sum of monthly over nodes.
func BuildNodeModes(nodes []Node, monthly func(Node) float64) []NodeModeLine {
	order := []Mode{ModeKarpenter, ModeAutoMode, ModeNodeGroup, ModeUnknown}
	lines := map[Mode]*NodeModeLine{}
	for _, n := range nodes {
		m := ModeOf(n.Labels)
		if lines[m] == nil {
			lines[m] = &NodeModeLine{Mode: m}
		}
		lines[m].Nodes++
		lines[m].Monthly += monthly(n)
	}
	var out []NodeModeLine
	for _, m := range order {
		if l := lines[m]; l != nil {
			out = append(out, *l)
		}
	}
	return out
}

// NodeModesTellSomething is false when there are no groups or the only group is ModeUnknown: then a node-mode section
// would only repeat the cluster's node cost, so the text report and the dashboard leave it out.
func NodeModesTellSomething(lines []NodeModeLine) bool {
	return len(lines) > 1 || (len(lines) == 1 && lines[0].Mode != ModeUnknown)
}
