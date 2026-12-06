package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
)

// ProjectControlSubject binds evidence to the target project, selected graph
// and control name. Evidence carries the digest of the control separately.
func ProjectControlSubject(project, graph ContentDigest, name string) (ResolvedArtifactIdentity, error) {
	source, _ := NewSourceID("project-local")
	return NewResolvedArtifactIdentity(source, project.String(), graph.String(), name)
}

func (s ProjectDependencySnapshot) ControlSubject(name string) (ResolvedArtifactIdentity, error) {
	if !s.Valid() || !slices.ContainsFunc(s.controls, func(control ProjectControlDigest) bool {
		return control.Name() == name
	}) {
		return ResolvedArtifactIdentity{}, errors.New("control is absent from the project snapshot")
	}
	hash := sha256.Sum256([]byte(s.Context().Target().String()))
	project, _ := NewSHA256Digest(hex.EncodeToString(hash[:]))
	return ProjectControlSubject(project, s.GraphDigest(), name)
}

type ProjectControlInspection struct {
	name      string
	run       RunID
	execution CheckExecution
	evidence  EvidenceReference
	findings  []Finding
}

func (i ProjectControlInspection) Name() string                { return i.name }
func (i ProjectControlInspection) RunID() RunID                { return i.run }
func (i ProjectControlInspection) Execution() CheckExecution   { return i.execution }
func (i ProjectControlInspection) Evidence() EvidenceReference { return i.evidence }

func (i ProjectControlInspection) Passed() bool {
	return i.execution.Status() == ExecutionCompleted && i.execution.Capability() == CapabilitySupported && len(i.findings) == 0
}

// WithControlInspection adds the result of the independently declared
// configuration check to the exact inspected dependency set.
func (s InspectedProjectSet) WithControlInspection(name string, run RunID, expected CheckRequirement, report InspectionReport, references []EvidenceReference) (InspectedProjectSet, error) {
	if !s.Valid() || s.control.name != "" || run.String() == "" || len(report.Executions()) != 1 || len(references) != 1 {
		return InspectedProjectSet{}, errors.New("project control inspection requires one bound report")
	}
	identity, err := s.snapshot.ControlSubject(name)
	if err != nil {
		return InspectedProjectSet{}, err
	}
	var digest ContentDigest
	for _, control := range s.snapshot.controls {
		if control.Name() == name {
			digest = control.Digest()
		}
	}
	for _, entry := range s.inspections {
		if entry.RunID() == run {
			return InspectedProjectSet{}, errors.New("project control Run duplicates a dependency Run")
		}
	}
	actual := report.Execution()
	if !expected.Required() || actual.Required() != expected.Required() || actual.ID() != expected.ID() ||
		actual.Kind() != expected.Kind() || actual.ProfileDigest() != expected.ProfileDigest() || expected.ProfileDigest().String() == "" {
		return InspectedProjectSet{}, errors.New("project control inspection differs from its required check")
	}
	items := report.Evidence()
	ref := references[0]
	if len(items) != 1 || items[0].Identity() != identity || items[0].Digest() != digest || items[0].ProfileDigest() != expected.ProfileDigest() ||
		items[0].ID() != ref.ID() || ref.Handle() != "evidence:"+run.String()+":"+ref.ID().String() {
		return InspectedProjectSet{}, errors.New("project control Evidence differs from the recorded subject")
	}
	s.control = ProjectControlInspection{name, run, actual, ref, report.Findings()}
	return s, nil
}

func (s InspectedProjectSet) ControlInspection() (ProjectControlInspection, bool) {
	return s.control, s.control.name != ""
}
