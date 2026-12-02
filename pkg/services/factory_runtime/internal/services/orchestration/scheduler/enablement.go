package scheduler

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/portpowered/infinite-you/pkg/platform/logging"
	interfaces "github.com/portpowered/infinite-you/pkg/services/factory_definitions"
	"github.com/portpowered/infinite-you/pkg/services/factory_runtime/internal/orchestrators/petri"
	"github.com/portpowered/infinite-you/pkg/services/factory_runtime/internal/services/orchestration/state"
	factorytoken "github.com/portpowered/infinite-you/pkg/services/factory_runtime/internal/services/orchestration/token"
	workerexecution "github.com/portpowered/infinite-you/pkg/services/workers"
)

// Enablement evaluates a runtime snapshot without retaining session dependencies.
type Enablement interface {
	FindEnabledTransitionsWithSnapshot(
		context.Context,
		*state.Net,
		*interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
		logging.Logger,
		func() time.Time,
		interfaces.RuntimeDefinitionLookup,
	) []interfaces.EnabledTransition
	ExpandRepeatedBindings(
		*state.Net,
		*interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
		[]interfaces.EnabledTransition,
		logging.Logger,
		func() time.Time,
		interfaces.RuntimeDefinitionLookup,
	) []interfaces.EnabledTransition
}

// EnablementEvaluator owns stateless transition evaluation behavior.
type EnablementEvaluator struct{}

// EnablementSelection carries the selected owner across the Wire construction
// boundary without publishing its engine-facing operational methods.
type EnablementSelection interface {
	selectedEnablement() any
}

func (e *EnablementEvaluator) selectedEnablement() any { return e }

// SelectedEnablement resolves the sealed construction value inside its owner.
func SelectedEnablement(selection EnablementSelection) Enablement {
	return selection.selectedEnablement().(*EnablementEvaluator)
}

// NewEnablementEvaluator constructs reusable behavior without capturing scope.
func NewEnablementEvaluator() *EnablementEvaluator { return &EnablementEvaluator{} }

// FindEnabledTransitionsWithSnapshot evaluates transitions with access to the
// broader runtime snapshot for guards that depend on dispatch history or time.
func (e *EnablementEvaluator) FindEnabledTransitionsWithSnapshot(
	ctx context.Context,
	n *state.Net,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	logger logging.Logger,
	now func() time.Time,
	runtimeConfig interfaces.RuntimeDefinitionLookup,
) []interfaces.EnabledTransition {
	var enabled []interfaces.EnabledTransition
	if snapshot == nil {
		return enabled
	}

	transitions := sortedTransitions(n.Transitions)
	for _, tr := range transitions {
		if et, ok := e.checkTransitionEnabled(ctx, tr, snapshot, logger, now, runtimeConfig); ok {
			logger.Info("enablement: transition enabled",
				"transitionID", tr.ID,
				"transitionName", tr.Name,
				"workerType", tr.WorkerType,
				"bindingCount", len(et.Bindings))
			enabled = append(enabled, et)
		}
	}

	logger.Debug("enablement: evaluation complete",
		"totalTransitions", len(n.Transitions),
		"enabledCount", len(enabled))

	return enabled
}

// checkTransitionEnabled evaluates a single transition and logs the reason if disabled.
// portos:func-length-exception owner=agent-factory reason=legacy-enable-evaluation-loop review=2026-07-18 removal=split-binding-phases-before-next-scheduler-expansion
func (e *EnablementEvaluator) checkTransitionEnabled(
	_ context.Context,
	tr *petri.Transition,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	logger logging.Logger,
	now func() time.Time,
	runtimeConfig interfaces.RuntimeDefinitionLookup,
) (interfaces.EnabledTransition, bool) {
	marking := &snapshot.Marking
	if tr.Type == petri.TransitionExhaustion && len(tr.OutputArcs) == 0 {
		// Output-less exhaustion transitions (the system time expiry) are
		// consumed in place by the circuit breaker. Dispatching one yields a
		// result with no arcs to route, which fails the whole engine tick.
		logger.Debug("enablement: transition disabled",
			"transitionID", tr.ID,
			"transitionName", tr.Name,
			"reason", "consume-only exhaustion transition is owned by the circuit breaker")
		return interfaces.EnabledTransition{}, false
	}
	if len(tr.InputArcs) == 0 {
		logger.Debug("enablement: transition disabled",
			"transitionID", tr.ID,
			"transitionName", tr.Name,
			"reason", "no input arcs")
		return interfaces.EnabledTransition{}, false
	}

	if et, enabled, handled := e.checkSingleTokenGuardedTransition(tr, snapshot, logger, now, runtimeConfig); handled {
		return et, enabled
	}

	// Separate unguarded and guarded arcs.
	var unguarded, guarded []int
	for i := range tr.InputArcs {
		if tr.InputArcs[i].Guard == nil {
			unguarded = append(unguarded, i)
		} else {
			guarded = append(guarded, i)
		}
	}

	guardBindings := make(map[string]*factorytoken.Token)
	result := make(map[string][]factorytoken.Token)
	arcModes := make(map[string]interfaces.ArcMode)

	// Phase 1: evaluate unguarded arcs to build bindings.
	for _, idx := range unguarded {
		arc := &tr.InputArcs[idx]
		candidates := stableTokens(marking.TokensInPlace(arc.PlaceID))
		matched := ApplyCardinality(candidates, arc.Cardinality)
		if matched == nil {
			logger.Debug("enablement: transition disabled",
				"transitionID", tr.ID,
				"transitionName", tr.Name,
				"reason", fmt.Sprintf("insufficient tokens for unguarded arc %q (place %s, cardinality %d, candidates %d)",
					arcKey(arc), arc.PlaceID, arc.Cardinality.Mode, len(candidates)))
			return interfaces.EnabledTransition{}, false
		}
		key := arcKey(arc)
		result[key] = matched
		arcModes[key] = arc.Mode
		if len(matched) > 0 {
			guardBindings[key] = &matched[0]
		}
	}

	// Phase 2: evaluate guarded arcs that do not require peer bindings first.
	var guardedPeerBinding []int
	for _, idx := range guarded {
		arc := &tr.InputArcs[idx]
		if guardRequiresPeerBinding(arc.Guard) {
			guardedPeerBinding = append(guardedPeerBinding, idx)
			continue
		}
		if !e.evaluateGuardedArc(tr, snapshot, arc, marking, guardBindings, result, arcModes, logger, now, runtimeConfig) {
			return interfaces.EnabledTransition{}, false
		}
	}

	// Phase 3: evaluate peer-binding guards after their match arcs are bound.
	for _, idx := range guardedPeerBinding {
		arc := &tr.InputArcs[idx]
		if !e.evaluateGuardedArc(tr, snapshot, arc, marking, guardBindings, result, arcModes, logger, now, runtimeConfig) {
			return interfaces.EnabledTransition{}, false
		}
	}
	if !e.bindingDependenciesMet(tr, snapshot, result) {
		logger.Debug("enablement: transition disabled",
			"transitionID", tr.ID,
			"transitionName", tr.Name,
			"reason", "dependency guard failed for selected binding")
		return interfaces.EnabledTransition{}, false
	}

	return interfaces.EnabledTransition{
		TransitionID: tr.ID,
		WorkerType:   tr.WorkerType,
		Bindings:     workerBindings(result),
		ArcModes:     arcModes,
	}, true
}

func (e *EnablementEvaluator) checkSingleTokenGuardedTransition(
	tr *petri.Transition,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	logger logging.Logger,
	now func() time.Time,
	runtimeConfig interfaces.RuntimeDefinitionLookup,
) (interfaces.EnabledTransition, bool, bool) {
	if !singleTokenGuardedTransition(tr) {
		return interfaces.EnabledTransition{}, false, false
	}
	if et, ok := e.findSingleTokenBindingTransition(tr, snapshot, now, runtimeConfig); ok {
		return et, true, true
	}
	if !shouldFailClosedSameNameJoin(tr, snapshot) {
		return interfaces.EnabledTransition{}, false, false
	}
	// The backtracking evaluator is the only binding path that can honor peer
	// guards whose authored guard lives on a different input arc. The legacy
	// phased fallback would bind an arbitrary unguarded peer first, allowing a
	// historical same-name child when the canonical current child is in another
	// state. Fail closed only when the canonical registration projection proves
	// that the current registered child is elsewhere.
	logger.Debug("enablement: transition disabled",
		"transitionID", tr.ID,
		"transitionName", tr.Name,
		"reason", "guard failed for registered single-token binding")
	return interfaces.EnabledTransition{}, false, true
}

func (e *EnablementEvaluator) evaluateGuardedArc(
	tr *petri.Transition,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	arc *petri.Arc,
	marking *petri.MarkingSnapshot,
	guardBindings map[string]*factorytoken.Token,
	result map[string][]factorytoken.Token,
	arcModes map[string]interfaces.ArcMode,
	logger logging.Logger,
	now func() time.Time,
	runtimeConfig interfaces.RuntimeDefinitionLookup,
) bool {
	candidates := stableTokens(marking.TokensInPlace(arc.PlaceID))
	guardMatched, ok := e.evaluateGuard(arc.Guard, petri.RuntimeGuardContext{
		Now:                      now(),
		CurrentTransitionID:      tr.ID,
		DispatchHistory:          snapshot.DispatchHistory,
		ActiveDispatches:         snapshot.Dispatches,
		RuntimeConfig:            runtimeConfig,
		TransitionWorkers:        transitionWorkerTypes(snapshot.Topology, tr),
		StateCategoryForPlace:    stateCategoryForPlace(snapshot.Topology),
		ParentChildRegistrations: marking.ParentChildRegistrations,
	}, candidates, guardBindings, marking, now)
	if !ok {
		logger.Debug("enablement: transition disabled",
			"transitionID", tr.ID,
			"transitionName", tr.Name,
			"reason", fmt.Sprintf("guard failed for arc %q (place %s, candidates %d)",
				arcKey(arc), arc.PlaceID, len(candidates)))
		return false
	}
	matched := ApplyCardinality(stableTokens(guardMatched), arc.Cardinality)
	if matched == nil {
		logger.Debug("enablement: transition disabled",
			"transitionID", tr.ID,
			"transitionName", tr.Name,
			"reason", fmt.Sprintf("insufficient tokens after guard for arc %q (place %s, cardinality %d, matched %d)",
				arcKey(arc), arc.PlaceID, arc.Cardinality.Mode, len(guardMatched)))
		return false
	}
	key := arcKey(arc)
	result[key] = matched
	arcModes[key] = arc.Mode
	if len(matched) > 0 {
		guardBindings[key] = &matched[0]
	}
	return true
}

func guardRequiresPeerBinding(guard petri.Guard) bool {
	if guard == nil {
		return false
	}
	switch typed := guard.(type) {
	case *petri.SameNameGuard, *petri.SameTraceIDGuard:
		return true
	case *petri.MatchesFieldsGuard:
		return typed.MatchBinding != ""
	case *petri.AllGuard:
		for _, nested := range typed.Guards {
			if guardRequiresPeerBinding(nested) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (e *EnablementEvaluator) findSingleTokenBindingTransition(tr *petri.Transition, snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net], now func() time.Time, runtimeConfig interfaces.RuntimeDefinitionLookup) (interfaces.EnabledTransition, bool) {
	if tr == nil || snapshot == nil || len(tr.InputArcs) == 0 {
		return interfaces.EnabledTransition{}, false
	}
	if !singleTokenGuardedTransition(tr) {
		return interfaces.EnabledTransition{}, false
	}
	search := e.newSingleTokenBindingSearch(tr, snapshot, nil, nil, now, runtimeConfig)
	if !search.search(0) {
		return interfaces.EnabledTransition{}, false
	}
	return search.enabledTransition(), true
}

func (e *EnablementEvaluator) newSingleTokenBindingSearch(tr *petri.Transition, snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net], excludedConsumeTokenIDs map[string]bool, excludedConsumeWorkIDs map[string]bool, now func() time.Time, runtimeConfig interfaces.RuntimeDefinitionLookup) *singleTokenBindingSearch {
	return &singleTokenBindingSearch{
		evaluator:               e,
		now:                     now,
		transition:              tr,
		snapshot:                snapshot,
		runtime:                 singleTokenRuntimeContext(tr, snapshot, now, runtimeConfig),
		order:                   singleTokenBindingOrder(tr),
		bindings:                make(map[string]*factorytoken.Token, len(tr.InputArcs)),
		result:                  make(map[string][]factorytoken.Token, len(tr.InputArcs)),
		arcModes:                make(map[string]interfaces.ArcMode, len(tr.InputArcs)),
		usedConsumeTokenIDs:     make(map[string]bool),
		excludedConsumeTokenIDs: excludedConsumeTokenIDs,
		excludedConsumeWorkIDs:  excludedConsumeWorkIDs,
	}
}

func (s *singleTokenBindingSearch) enabledTransition() interfaces.EnabledTransition {
	return interfaces.EnabledTransition{
		TransitionID: s.transition.ID,
		WorkerType:   s.transition.WorkerType,
		Bindings:     workerBindings(s.result),
		ArcModes:     s.arcModes,
	}
}

func singleTokenGuardedTransition(tr *petri.Transition) bool {
	hasGuard := false
	for i := range tr.InputArcs {
		if !isSingleTokenCardinality(tr.InputArcs[i].Cardinality) {
			return false
		}
		if tr.InputArcs[i].Guard != nil {
			hasGuard = true
		}
	}
	return hasGuard
}

func singleTokenBindingOrder(tr *petri.Transition) []int {
	order := make([]int, 0, len(tr.InputArcs))
	for i := range tr.InputArcs {
		if tr.InputArcs[i].Guard == nil {
			order = append(order, i)
		}
	}
	for i := range tr.InputArcs {
		if tr.InputArcs[i].Guard != nil && !guardRequiresPeerBinding(tr.InputArcs[i].Guard) {
			order = append(order, i)
		}
	}
	for i := range tr.InputArcs {
		if guardRequiresPeerBinding(tr.InputArcs[i].Guard) {
			order = append(order, i)
		}
	}
	return order
}

func singleTokenRuntimeContext(
	tr *petri.Transition,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	now func() time.Time,
	runtimeConfig interfaces.RuntimeDefinitionLookup,
) petri.RuntimeGuardContext {
	return petri.RuntimeGuardContext{
		Now:                      now(),
		CurrentTransitionID:      tr.ID,
		DispatchHistory:          snapshot.DispatchHistory,
		ActiveDispatches:         snapshot.Dispatches,
		RuntimeConfig:            runtimeConfig,
		TransitionWorkers:        transitionWorkerTypes(snapshot.Topology, tr),
		StateCategoryForPlace:    stateCategoryForPlace(snapshot.Topology),
		ParentChildRegistrations: snapshot.Marking.ParentChildRegistrations,
	}
}

func stateCategoryForPlace(topology *state.Net) func(string) string {
	if topology == nil || len(topology.WorkTypes) == 0 {
		return nil
	}
	return func(placeID string) string {
		return string(topology.StateCategoryForPlace(placeID))
	}
}

type singleTokenBindingSearch struct {
	evaluator               *EnablementEvaluator
	now                     func() time.Time
	transition              *petri.Transition
	snapshot                *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net]
	runtime                 petri.RuntimeGuardContext
	order                   []int
	bindings                map[string]*factorytoken.Token
	result                  map[string][]factorytoken.Token
	arcModes                map[string]interfaces.ArcMode
	usedConsumeTokenIDs     map[string]bool
	excludedConsumeTokenIDs map[string]bool
	excludedConsumeWorkIDs  map[string]bool
}

func (s *singleTokenBindingSearch) search(position int) bool {
	if position >= len(s.order) {
		return s.evaluator.bindingDependenciesMet(s.transition, s.snapshot, s.result)
	}

	arc := &s.transition.InputArcs[s.order[position]]
	key := arcKey(arc)
	candidates := stableTokens(s.snapshot.Marking.TokensInPlace(arc.PlaceID))
	if len(candidates) == 0 {
		return false
	}

	for _, candidate := range s.matchedCandidates(arc, candidates) {
		if !s.tryCandidate(position, arc, key, candidate) {
			continue
		}
		return true
	}
	return false
}

func (e *EnablementEvaluator) bindingDependenciesMet(
	tr *petri.Transition,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	bindings map[string][]factorytoken.Token,
) bool {
	if tr == nil || !transitionUsesDependencyGuard(tr) {
		return true
	}
	if snapshot == nil {
		return false
	}
	return (&petri.DependencyGuard{}).AllDependenciesMet(bindings, &snapshot.Marking)
}

func transitionUsesDependencyGuard(tr *petri.Transition) bool {
	if tr == nil {
		return false
	}
	for i := range tr.InputArcs {
		if guardUsesDependencyGuard(tr.InputArcs[i].Guard) {
			return true
		}
	}
	return false
}

func guardUsesDependencyGuard(guard petri.Guard) bool {
	switch typed := guard.(type) {
	case *petri.DependencyGuard:
		return true
	case *petri.AllGuard:
		for _, nested := range typed.Guards {
			if guardUsesDependencyGuard(nested) {
				return true
			}
		}
	}
	return false
}

func (s *singleTokenBindingSearch) matchedCandidates(arc *petri.Arc, candidates []factorytoken.Token) []factorytoken.Token {
	if arc.Guard == nil {
		if matched, handled := s.sameNamePeerCandidates(arc, candidates); handled {
			return matched
		}
		return candidates
	}
	guardMatched, ok := s.evaluator.evaluateGuard(arc.Guard, s.runtime, candidates, s.bindings, &s.snapshot.Marking, s.now)
	if !ok || len(guardMatched) == 0 {
		return nil
	}
	return stableTokens(guardMatched)
}

func (s *singleTokenBindingSearch) tryCandidate(position int, arc *petri.Arc, key string, candidate factorytoken.Token) bool {
	if arc.Mode != interfaces.ArcModeObserve {
		if s.usedConsumeTokenIDs[candidate.ID] || s.excludedConsumeTokenIDs[candidate.ID] {
			return false
		}
		if candidate.Color.WorkID != "" && s.excludedConsumeWorkIDs[candidate.Color.WorkID] {
			return false
		}
	}

	candidateCopy := candidate
	s.bindings[key] = &candidateCopy
	s.result[key] = []factorytoken.Token{candidateCopy}
	s.arcModes[key] = arc.Mode
	if arc.Mode != interfaces.ArcModeObserve {
		s.usedConsumeTokenIDs[candidate.ID] = true
	}

	if s.search(position + 1) {
		return true
	}

	delete(s.bindings, key)
	delete(s.result, key)
	delete(s.arcModes, key)
	if arc.Mode != interfaces.ArcModeObserve {
		delete(s.usedConsumeTokenIDs, candidate.ID)
	}
	return false
}

func (e *EnablementEvaluator) evaluateGuard(guard petri.Guard, runtime petri.RuntimeGuardContext, candidates []factorytoken.Token, bindings map[string]*factorytoken.Token, marking *petri.MarkingSnapshot, now func() time.Time) ([]factorytoken.Token, bool) {
	if guard == nil {
		return nil, false
	}
	if runtimeGuard, ok := guard.(petri.RuntimeGuard); ok {
		return runtimeGuard.EvaluateRuntime(runtime, candidates, bindings, marking)
	}
	if clocked, ok := guard.(petri.ClockedGuard); ok {
		return clocked.EvaluateAt(now(), candidates, bindings, marking)
	}
	return guard.Evaluate(candidates, bindings, marking)
}

func transitionWorkerTypes(topology *state.Net, current *petri.Transition) map[string]string {
	if topology == nil || len(topology.Transitions) == 0 {
		if current == nil || current.ID == "" || current.WorkerType == "" {
			return nil
		}
		return map[string]string{current.ID: current.WorkerType}
	}
	workersByTransition := make(map[string]string, len(topology.Transitions))
	for transitionID, transition := range topology.Transitions {
		if transition == nil || transition.WorkerType == "" {
			continue
		}
		workersByTransition[transitionID] = transition.WorkerType
	}
	return workersByTransition
}

// ExpandRepeatedBindings converts single-token work transitions into one enabled
// candidate per disjoint token binding. It is intended for schedulers that can
// batch multiple firings of the same transition in a tick.
func (e *EnablementEvaluator) ExpandRepeatedBindings(
	n *state.Net,
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
	enabled []interfaces.EnabledTransition,
	_ logging.Logger,
	now func() time.Time,
	runtimeConfig interfaces.RuntimeDefinitionLookup,
) []interfaces.EnabledTransition {
	if n == nil || snapshot == nil || len(enabled) == 0 {
		return enabled
	}

	expanded := make([]interfaces.EnabledTransition, 0, len(enabled))
	for _, et := range enabled {
		tr, ok := n.Transitions[et.TransitionID]
		if !ok {
			expanded = append(expanded, et)
			continue
		}
		if transitionUsesSameNameGuard(tr) {
			expanded = append(expanded, e.expandRepeatedSameNameBindings(tr, snapshot, et, now, runtimeConfig)...)
			continue
		}
		expanded = append(expanded, expandRepeatedCardinalityOneBindings(tr, &snapshot.Marking, et)...)
	}
	return expanded
}

func (e *EnablementEvaluator) expandRepeatedSameNameBindings(tr *petri.Transition, snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net], base interfaces.EnabledTransition, now func() time.Time, runtimeConfig interfaces.RuntimeDefinitionLookup) []interfaces.EnabledTransition {
	if !singleTokenGuardedTransition(tr) || !transitionHasConsumableWorkInput(tr, &snapshot.Marking) {
		return []interfaces.EnabledTransition{base}
	}

	excludedTokenIDs, excludedWorkIDs := activeConsumedBindingIdentities(snapshot)
	expanded := make([]interfaces.EnabledTransition, 0, len(base.Bindings))
	for {
		search := e.newSingleTokenBindingSearch(tr, snapshot, excludedTokenIDs, excludedWorkIDs, now, runtimeConfig)
		if !search.search(0) {
			break
		}
		expanded = append(expanded, search.enabledTransition())
		if !excludeSelectedConsumeBindings(tr, search.result, excludedTokenIDs, excludedWorkIDs) {
			break
		}
	}
	if len(expanded) == 0 {
		if bindingUsesExcludedConsumeIdentity(base, excludedTokenIDs, excludedWorkIDs) {
			return nil
		}
		// Some SAME_NAME shapes intentionally use the legacy phased evaluator
		// when no registered current-child binding exists. Preserve that valid
		// single binding when guard-aware repeated search has nothing to expand.
		return []interfaces.EnabledTransition{base}
	}
	return expanded
}

func bindingUsesExcludedConsumeIdentity(
	binding interfaces.EnabledTransition,
	excludedTokenIDs map[string]bool,
	excludedWorkIDs map[string]bool,
) bool {
	for key, workerTokens := range binding.Bindings {
		if binding.ArcModes[key] == interfaces.ArcModeObserve {
			continue
		}
		for _, workerToken := range workerTokens {
			token := factorytoken.FromWorker(workerToken)
			if excludedTokenIDs[token.ID] || (token.Color.WorkID != "" && excludedWorkIDs[token.Color.WorkID]) {
				return true
			}
		}
	}
	return false
}

func transitionHasConsumableWorkInput(tr *petri.Transition, marking *petri.MarkingSnapshot) bool {
	for index := range tr.InputArcs {
		arc := &tr.InputArcs[index]
		if arc.Mode == interfaces.ArcModeObserve {
			continue
		}
		if containsWorkCandidateToken(marking.TokensInPlace(arc.PlaceID)) {
			return true
		}
	}
	return false
}

func activeConsumedBindingIdentities(
	snapshot *interfaces.EngineStateSnapshot[petri.MarkingSnapshot, *state.Net],
) (map[string]bool, map[string]bool) {
	tokenIDs := make(map[string]bool)
	workIDs := make(map[string]bool)
	completed := make(map[string]bool, len(snapshot.Results))
	for _, result := range snapshot.Results {
		completed[result.DispatchID] = true
	}
	for dispatchID, dispatch := range snapshot.Dispatches {
		if dispatch == nil {
			continue
		}
		// Results are applied after dispatch selection in the engine tick. Once a
		// result exists, its output token may legitimately retain the same Work
		// identity as the consumed input and must remain eligible in this pass.
		if completed[dispatchID] || completed[dispatch.DispatchID] {
			continue
		}
		for _, workerToken := range dispatch.ConsumedTokens {
			token := factorytoken.FromWorker(workerToken)
			tokenIDs[token.ID] = true
			if token.Color.WorkID != "" {
				workIDs[token.Color.WorkID] = true
			}
		}
	}
	return tokenIDs, workIDs
}

func excludeSelectedConsumeBindings(
	tr *petri.Transition,
	bindings map[string][]factorytoken.Token,
	excludedTokenIDs map[string]bool,
	excludedWorkIDs map[string]bool,
) bool {
	added := false
	for index := range tr.InputArcs {
		arc := &tr.InputArcs[index]
		if arc.Mode == interfaces.ArcModeObserve {
			continue
		}
		for _, token := range bindings[arcKey(arc)] {
			if !excludedTokenIDs[token.ID] {
				excludedTokenIDs[token.ID] = true
				added = true
			}
			if token.Color.WorkID != "" {
				excludedWorkIDs[token.Color.WorkID] = true
			}
		}
	}
	return added
}

func expandRepeatedCardinalityOneBindings(tr *petri.Transition, marking *petri.MarkingSnapshot, base interfaces.EnabledTransition) []interfaces.EnabledTransition {
	if tr == nil || marking == nil || len(tr.InputArcs) == 0 {
		return []interfaces.EnabledTransition{base}
	}

	arcTokens, candidateCount, hasWorkInput, ok := repeatedBindingArcTokens(tr, marking)
	if !ok || !hasWorkInput || candidateCount <= 1 {
		return []interfaces.EnabledTransition{base}
	}
	return expandRepeatedBindingCandidates(tr, base, arcTokens, candidateCount)
}

func repeatedBindingArcTokens(
	tr *petri.Transition,
	marking *petri.MarkingSnapshot,
) (map[string][]factorytoken.Token, int, bool, bool) {
	arcTokens := make(map[string][]factorytoken.Token)
	candidateCount := 0
	hasWorkInput := false
	for i := range tr.InputArcs {
		key, tokens, count, hasWorkToken, ok := repeatedBindingTokensForInput(&tr.InputArcs[i], marking, candidateCount)
		if !ok {
			return nil, 0, false, false
		}
		arcTokens[key] = tokens
		candidateCount = count
		hasWorkInput = hasWorkInput || hasWorkToken
	}
	return arcTokens, candidateCount, hasWorkInput, true
}

func repeatedBindingTokensForInput(
	arc *petri.Arc,
	marking *petri.MarkingSnapshot,
	currentCandidateCount int,
) (string, []factorytoken.Token, int, bool, bool) {
	if !isSingleTokenCardinality(arc.Cardinality) {
		return "", nil, 0, false, false
	}
	key := arcKey(arc)
	tokens, ok := repeatedBindingTokensForArc(arc, marking)
	if !ok {
		return "", nil, 0, false, false
	}
	candidateCount := currentCandidateCount
	hasWorkInput := false
	if arc.Mode != interfaces.ArcModeObserve {
		candidateCount = minPositiveCandidateCount(candidateCount, len(tokens))
		hasWorkInput = containsWorkCandidateToken(tokens)
	}
	return key, tokens, candidateCount, hasWorkInput, true
}

func repeatedBindingTokensForArc(arc *petri.Arc, marking *petri.MarkingSnapshot) ([]factorytoken.Token, bool) {
	tokens := stableTokens(marking.TokensInPlace(arc.PlaceID))
	if len(tokens) == 0 {
		return nil, false
	}
	if arc.Guard == nil {
		return tokens, true
	}
	dependencyGuard, ok := arc.Guard.(*petri.DependencyGuard)
	if !ok {
		return nil, false
	}
	matched, ok := dependencyGuard.Evaluate(tokens, nil, marking)
	if !ok || len(matched) == 0 {
		return nil, false
	}
	return stableTokens(matched), true
}

func minPositiveCandidateCount(current int, candidate int) int {
	if current == 0 || candidate < current {
		return candidate
	}
	return current
}

func containsWorkCandidateToken(tokens []factorytoken.Token) bool {
	for _, token := range tokens {
		if isWorkCandidateToken(token) {
			return true
		}
	}
	return false
}

func expandRepeatedBindingCandidates(
	tr *petri.Transition,
	base interfaces.EnabledTransition,
	arcTokens map[string][]factorytoken.Token,
	candidateCount int,
) []interfaces.EnabledTransition {
	expanded := make([]interfaces.EnabledTransition, 0, candidateCount)
	for candidateIndex := 0; candidateIndex < candidateCount; candidateIndex++ {
		bindings := make(map[string][]factorytoken.Token, len(base.Bindings))
		arcModes := make(map[string]interfaces.ArcMode, len(base.ArcModes))
		for i := range tr.InputArcs {
			arc := &tr.InputArcs[i]
			key := arcKey(arc)
			arcModes[key] = arc.Mode
			if arc.Mode == interfaces.ArcModeObserve {
				bindings[key] = runtimeTokens(base.Bindings[key])
				continue
			}
			bindings[key] = []factorytoken.Token{arcTokens[key][candidateIndex]}
		}
		expanded = append(expanded, interfaces.EnabledTransition{
			TransitionID: base.TransitionID,
			WorkerType:   base.WorkerType,
			Bindings:     workerBindings(bindings),
			ArcModes:     arcModes,
		})
	}
	return expanded
}

func workerBindings(bindings map[string][]factorytoken.Token) map[string][]workerexecution.Token {
	if len(bindings) == 0 {
		return nil
	}
	projected := make(map[string][]workerexecution.Token, len(bindings))
	for name, tokens := range bindings {
		projected[name] = make([]workerexecution.Token, len(tokens))
		for index, value := range tokens {
			projected[name][index] = factorytoken.ToWorker(value)
		}
	}
	return projected
}

func runtimeTokens(tokens []workerexecution.Token) []factorytoken.Token {
	if len(tokens) == 0 {
		return nil
	}
	projected := make([]factorytoken.Token, len(tokens))
	for index, value := range tokens {
		projected[index] = factorytoken.FromWorker(value)
	}
	return projected
}

func isSingleTokenCardinality(cardinality petri.ArcCardinality) bool {
	if cardinality.Mode == petri.CardinalityOne {
		return true
	}
	return cardinality.Mode == petri.CardinalityN && cardinality.Count == 1
}

func isWorkCandidateToken(token factorytoken.Token) bool {
	if token.Color.DataType == factorytoken.DataTypeResource {
		return false
	}
	return token.Color.DataType == factorytoken.DataTypeWork ||
		token.Color.WorkID != "" ||
		token.Color.WorkTypeID != "" ||
		token.Color.TraceID != ""
}

// arcKey returns the binding key for an arc: its Name if set, otherwise its ID.
func arcKey(arc *petri.Arc) string {
	if arc.Name != "" {
		return arc.Name
	}
	return arc.ID
}

func sortedTransitions(transitions map[string]*petri.Transition) []*petri.Transition {
	ordered := make([]*petri.Transition, 0, len(transitions))
	for _, tr := range transitions {
		ordered = append(ordered, tr)
	}
	sort.Slice(ordered, func(i, j int) bool {
		left := transitionSortID(ordered[i])
		right := transitionSortID(ordered[j])
		if left == right {
			return transitionSortName(ordered[i]) < transitionSortName(ordered[j])
		}
		return left < right
	})
	return ordered
}

func transitionSortID(tr *petri.Transition) string {
	if tr == nil {
		return ""
	}
	return tr.ID
}

func transitionSortName(tr *petri.Transition) string {
	if tr == nil {
		return ""
	}
	return tr.Name
}

func stableTokens(tokens []factorytoken.Token) []factorytoken.Token {
	if len(tokens) < 2 {
		return tokens
	}
	ordered := append([]factorytoken.Token(nil), tokens...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].ID == ordered[j].ID {
			return ordered[i].PlaceID < ordered[j].PlaceID
		}
		return ordered[i].ID < ordered[j].ID
	})
	return ordered
}

// ApplyCardinality selects the appropriate number of tokens from matched candidates
// based on the arc's cardinality mode. Returns nil if the cardinality cannot be satisfied.
func ApplyCardinality(tokens []factorytoken.Token, cardinality petri.ArcCardinality) []factorytoken.Token {
	switch cardinality.Mode {
	case petri.CardinalityOne:
		if len(tokens) < 1 {
			return nil
		}
		return tokens[:1]

	case petri.CardinalityAll:
		if len(tokens) == 0 {
			return nil
		}
		return tokens

	case petri.CardinalityN:
		if len(tokens) < cardinality.Count {
			return nil
		}
		return tokens[:cardinality.Count]

	case petri.CardinalityAllTerminal:
		if len(tokens) == 0 {
			return nil
		}
		return tokens

	case petri.CardinalityZeroOrMore:
		if tokens == nil {
			return []factorytoken.Token{}
		}
		return tokens

	default:
		return nil
	}
}

var _ Enablement = (*EnablementEvaluator)(nil)
