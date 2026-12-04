package promotion

import (
	"context"
	"errors"

	artifact "github.com/rahoney/heliopause/internal/artifact/terraformprovider"
	"github.com/rahoney/heliopause/internal/core/domain"
)

type terraformConfigurationRecord struct {
	Run     string `json:"run"`
	Profile string `json:"profile"`
	SHA256  string `json:"sha256"`
}

// WithConfigurationCheck requires current configuration approval for new
// staging. A retained receipt still proves the checks it originally recorded.
func (c *TerraformVerifiedCache) WithConfigurationCheck(profile domain.ContentDigest) (*TerraformVerifiedCache, error) {
	if c == nil || c.configurationProfile.String() != "" || profile.String() == "" {
		return nil, errors.New("terraform cache needs a configured project source profile")
	}
	configured := *c
	configured.configurationProfile = profile
	return &configured, nil
}

func (c *TerraformVerifiedCache) configurationRecord(ctx context.Context, doc terraformCacheDocument, set domain.InspectedProjectSet) (*terraformConfigurationRecord, error) {
	control, present := set.ControlInspection()
	if !present {
		if c.configurationProfile.String() != "" {
			return nil, errors.New("terraform cache is missing required configuration inspection")
		}
		return nil, nil
	}
	actual := control.Execution()
	if !control.Passed() || control.Name() != artifact.ConfigurationControl || actual.ID().String() != artifact.ConfigurationSourceCheck ||
		control.Evidence().ID().String() != artifact.ConfigurationSourceEvidence ||
		(c.configurationProfile.String() != "" && c.configurationProfile != actual.ProfileDigest()) {
		return nil, errors.New("terraform cache requires matching configuration approval")
	}
	record := terraformConfigurationRecord{Run: control.RunID().String(), Profile: actual.ProfileDigest().String()}
	hash, err := c.readConfigurationEvidence(ctx, doc, record)
	if err != nil {
		return nil, err
	}
	record.SHA256 = hash.String()
	return &record, nil
}

func (c *TerraformVerifiedCache) readConfigurationEvidence(ctx context.Context, doc terraformCacheDocument, record terraformConfigurationRecord) (domain.ContentDigest, error) {
	var controlSHA string
	for _, control := range doc.Controls {
		if control.Path == artifact.ConfigurationControl {
			if controlSHA != "" {
				return domain.ContentDigest{}, errors.New("terraform configuration control is duplicated")
			}
			controlSHA = control.SHA256
		}
	}
	digest, controlErr := domain.NewSHA256Digest(controlSHA)
	project, projectErr := domain.NewSHA256Digest(doc.Project)
	graph, graphErr := domain.NewSHA256Digest(doc.Graph)
	profile, profileErr := domain.NewSHA256Digest(record.Profile)
	run, runErr := domain.ParseRunID(record.Run)
	if err := errors.Join(controlErr, projectErr, graphErr, profileErr, runErr); err != nil {
		return domain.ContentDigest{}, errors.New("terraform configuration Evidence binding is invalid")
	}
	identity, err := domain.ProjectControlSubject(project, graph, artifact.ConfigurationControl)
	if err != nil {
		return domain.ContentDigest{}, err
	}
	id, _ := domain.NewEvidenceID(artifact.ConfigurationSourceEvidence)
	ref, err := domain.NewEvidenceReference(id, "evidence:"+run.String()+":"+id.String())
	if err != nil {
		return domain.ContentDigest{}, err
	}
	item, hash, err := c.evidence.ReadReference(ctx, run, ref, identity, digest)
	if err != nil || item.ID() != id || item.CheckID().String() != artifact.ConfigurationSourceCheck || item.ProfileDigest() != profile ||
		item.Kind() != artifact.ConfigurationSourceClear || item.Identity() != identity || item.Digest() != digest || hash.String() == "" {
		return domain.ContentDigest{}, errors.New("terraform configuration Evidence is missing, changed or not approved")
	}
	return hash, nil
}
