/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
)

const (
	tierEfficient = "efficient"
	tierPremium   = "premium"

	// The cards the tier tests stage: one for every run, one only for small
	// models.
	tierSkillCard     = "javaee"
	tierGuardrailCard = "guardrails"
)

func tierGateway(name, tier string) *konveyoriov1alpha1.Gateway {
	return &konveyoriov1alpha1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: skillTestNS},
		Spec: konveyoriov1alpha1.GatewaySpec{
			Provider: "openai",
			Model:    konveyoriov1alpha1.GatewayModel{Name: "m", ContextWindow: 1, Tier: tier},
		},
	}
}

// tierAgent references a card for every run and a guardrail card limited to
// the efficient tier.
func tierAgent() *konveyoriov1alpha1.Agent {
	a := agentWithCards(tierSkillCard)
	a.Spec.SkillCards = append(a.Spec.SkillCards, konveyoriov1alpha1.AgentSkillCardRef{
		Ref: tierGuardrailCard, Tiers: []string{tierEfficient},
	})
	return a
}

func tierCards() []*konveyoriov1alpha1.SkillCard {
	names := []string{tierSkillCard, tierGuardrailCard}
	cards := make([]*konveyoriov1alpha1.SkillCard, 0, len(names))
	for _, name := range names {
		cards = append(cards, skillCard(name, func(sc *konveyoriov1alpha1.SkillCard) {
			sc.Spec.Source = testSkillRepo
			sc.Spec.SubPath = name
		}))
	}
	return cards
}

func runOn(gateway string) *konveyoriov1alpha1.AgentRun {
	run := agentRun("run")
	run.Spec.Gateway = gateway
	return run
}

func declaredNames(t *testing.T, r *AgentRunReconciler, run *konveyoriov1alpha1.AgentRun,
	agent *konveyoriov1alpha1.Agent) []string {
	t.Helper()
	got, err := r.resolveSkillVolumes(context.Background(), run, agent)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	names := make([]string, 0, len(got.declared))
	for _, d := range got.declared {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	return names
}

// A card limited to a tier is loaded on a Gateway of that tier, next to the
// cards every run gets.
func TestResolveSkillVolumesLoadsCardForGatewayTier(t *testing.T) {
	cards := tierCards()
	r := newSkillReconciler(t, cards[0], cards[1], tierGateway("local", tierEfficient))

	got := declaredNames(t, r, runOn("local"), tierAgent())
	if want := []string{tierGuardrailCard, tierSkillCard}; !slices.Equal(got, want) {
		t.Errorf("declared %v, want %v", got, want)
	}
}

// On a Gateway of another tier the limited card is left out and the rest load.
func TestResolveSkillVolumesSkipsCardForOtherTier(t *testing.T) {
	cards := tierCards()
	r := newSkillReconciler(t, cards[0], cards[1], tierGateway("frontier", tierPremium))

	got := declaredNames(t, r, runOn("frontier"), tierAgent())
	if want := []string{tierSkillCard}; !slices.Equal(got, want) {
		t.Errorf("declared %v, want %v", got, want)
	}
}

// A Gateway that declares no tier gets only the cards with no tiers: unset
// means no tier-specific behavior, not a default tier.
func TestResolveSkillVolumesUntieredGatewaySkipsTieredCards(t *testing.T) {
	cards := tierCards()
	r := newSkillReconciler(t, cards[0], cards[1], tierGateway("plain", ""))

	got := declaredNames(t, r, runOn("plain"), tierAgent())
	if want := []string{tierSkillCard}; !slices.Equal(got, want) {
		t.Errorf("declared %v, want %v", got, want)
	}
}

// Without a tier-limited ref the Gateway is never read, so Agents that do not
// use tiers resolve exactly as before, even before their Gateway exists.
func TestResolveSkillVolumesIgnoresGatewayWithoutTieredRefs(t *testing.T) {
	cards := tierCards()
	r := newSkillReconciler(t, cards[0])

	got := declaredNames(t, r, runOn("not-created-yet"), agentWithCards(tierSkillCard))
	if want := []string{tierSkillCard}; !slices.Equal(got, want) {
		t.Errorf("declared %v, want %v", got, want)
	}
}

// With a tier-limited ref the tier decides what the run gets, so a Gateway
// that cannot be read fails the resolution instead of guessing.
func TestResolveSkillVolumesFailsWhenTierCannotBeRead(t *testing.T) {
	cards := tierCards()
	r := newSkillReconciler(t, cards[0], cards[1])

	if _, err := r.resolveSkillVolumes(context.Background(), runOn("missing"), tierAgent()); err == nil {
		t.Fatal("want an error for a missing Gateway when a ref names tiers")
	}
}
