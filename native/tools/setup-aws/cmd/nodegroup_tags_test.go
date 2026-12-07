package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// withoutEKSTags drops the writes that tag what EKS and Auto Scaling made
// for a node group (nodegroup_tags.go), for the tests that pin the other
// writes of a run.
func withoutEKSTags(w []string) []string {
	var out []string
	for _, x := range w {
		if !strings.HasPrefix(x, "CreateTags lt-eks-") && !strings.HasPrefix(x, "CreateTags fleet-") {
			out = append(out, x)
		}
	}
	return out
}

// eksMade lists the launch templates and fleets of one node group in the fake.
func eksMade(f *clusterFake, ng string) (lts, fleets []string) {
	for id, lt := range f.lts {
		if lt.lt.LaunchTemplateName != nil && strings.HasPrefix(aws.ToString(lt.lt.LaunchTemplateName), "eks-"+ng+"-") {
			lts = append(lts, id)
		}
	}
	for _, i := range f.asgs["eks-"+ng+"-asg"].Instances {
		fleets = append(fleets, aws.ToString(f.insts[aws.ToString(i.InstanceId)].Tags[0].Value))
	}
	return
}

func hasTags(tags map[string]string) bool {
	return tags["auto-delete"] == "no" && tags["project"] == "agent-substrate" && tags[OwnerTagKey] == "demo.us-west-2"
}

// Both resources EKS makes for each managed node group carry the
// deployment's tags after create cluster, and a rerun writes nothing.
func TestCreateClusterTagsWhatEKSMakesForNodeGroups(t *testing.T) {
	f := newClusterFake()
	if err := clusterTestRun(t, f, false).run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, ng := range []string{"system", "gvisor", "microvm"} {
		lts, fleets := eksMade(f, ng)
		if len(lts) != 1 || len(fleets) != 1 {
			t.Fatalf("%s: templates %v, fleets %v", ng, lts, fleets)
		}
		if !hasTags(ec2TagMap(f.lts[lts[0]].lt.Tags)) || !hasTags(ec2TagMap(f.fleets[fleets[0]].Tags)) {
			t.Errorf("%s: template %v, fleet %v", ng, f.lts[lts[0]].lt.Tags, f.fleets[fleets[0]].Tags)
		}
		if tags := ec2TagMap(f.lts[lts[0]].lt.Tags); tags["eks:nodegroup-name"] != ng {
			t.Errorf("%s: EKS's own tags were lost: %v", ng, tags)
		}
	}
	f.writes = nil
	if err := clusterTestRun(t, f, false).run(context.Background()); err != nil || len(f.writes) != 0 {
		t.Errorf("rerun: %v, writes %v", err, f.writes)
	}
}

// Mutant: AWS refuses the tag on exactly one resource, so exactly one
// condition fails. The run fails, names that resource, and names nothing else.
func TestCreateClusterFailsOnAnUntaggedFleetOrTemplate(t *testing.T) {
	for _, tc := range []struct {
		name string
		pick func(lts, fleets []string) string
	}{
		{"fleet", func(_, fleets []string) string { return fleets[0] }},
		{"template", func(lts, _ []string) string { return lts[0] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClusterFake()
			f.eksNodegroupHook = func(f *clusterFake) {
				lts, fleets := eksMade(f, "gvisor")
				f.refuseTag = map[string]bool{tc.pick(lts, fleets): true}
			}
			err := clusterTestRun(t, f, false).run(context.Background())
			lts, fleets := eksMade(f, "gvisor")
			bad := tc.pick(lts, fleets)
			if err == nil || !strings.Contains(err.Error(), bad) || !strings.Contains(err.Error(), "node group gvisor") {
				t.Fatalf("err = %v, want one naming %s", err, bad)
			}
			for _, other := range append(append([]string{}, lts...), fleets...) {
				if other != bad && strings.Contains(err.Error(), other) {
					t.Errorf("err names %s, which is tagged: %v", other, err)
				}
			}
			// Once AWS allows the tag, a rerun tags it and the check passes.
			f.refuseTag = nil
			if err := clusterTestRun(t, f, false).run(context.Background()); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			if got := ec2TagMap(*f.tagsOf(bad)); !hasTags(got) {
				t.Errorf("%s tags after the rerun: %v", bad, got)
			}
		})
	}
}

// A scale-out makes a new, untagged fleet: the next run tags it, once, and
// nothing else.
func TestCreateClusterRerunTagsAFleetOfAScaleOut(t *testing.T) {
	f := newClusterFake()
	if err := clusterTestRun(t, f, false).run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.eksLaunches("microvm")
	_, fleets := eksMade(f, "microvm")
	if len(fleets) != 2 {
		t.Fatalf("fleets %v", fleets)
	}
	f.writes = nil
	if err := clusterTestRun(t, f, false).run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 || f.writes[0] != "CreateTags "+fleets[1] || !hasTags(ec2TagMap(f.fleets[fleets[1]].Tags)) {
		t.Errorf("writes %v, fleets %v", f.writes, fleets)
	}
}

// Teardown leaves EKS's eks-<uuid> template while its node group exists, and
// deletes one a deleted node group left behind, like any other tagged template.
func TestTeardownLeavesEKSTemplateWhileItsNodeGroupExists(t *testing.T) {
	f := fullDeployment()
	eks := func() *tdObj {
		return &tdObj{kind: kLT, id: "lt-eks", name: "eks-system-uuid", tags: own("eks:nodegroup-name", "system", "eks:cluster-name", "demo")}
	}
	f.put(eks())
	e, _, _ := tdTestEnv(t, f, false, false)
	ts, rs, err := e.stepLaunchTemplates(context.Background())
	if err != nil || len(rs) != 0 {
		t.Fatalf("targets %v, refusals %v, err %v", ts, rs, err)
	}
	var ids []string
	for _, x := range ts {
		ids = append(ids, x.id)
	}
	if got := strings.Join(ids, " "); strings.Contains(got, "lt-eks") || !strings.Contains(got, "lt-1") {
		t.Errorf("node group exists: targets %q, want the derived templates but not lt-eks", got)
	}
	f.remove(f.get("nodegroup", "system"))
	f.put(eks()) // the template outlives the node group
	ts, _, err = e.stepLaunchTemplates(context.Background())
	ids = nil
	for _, x := range ts {
		ids = append(ids, x.id)
	}
	if err != nil || !strings.Contains(strings.Join(ids, " "), "lt-eks") {
		t.Errorf("node group gone: targets %q, err %v, want lt-eks too", ids, err)
	}
}
