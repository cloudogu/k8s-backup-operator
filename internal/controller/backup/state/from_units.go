package state

import (
	"encoding/json/v2"
	"errors"
	"fmt"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
)

// FromUnits rebuilds the backup state from the provider backups of the units of one backup. It is the counterpart
// of CommonLabels, CommonUnitAnnotations and GlobalConfigUnitAnnotations.
//
// The annotations of the units are the source of truth, not the current state of the cluster. Every unit carries
// the same common labels and annotations, so the first unit is enough to rebuild them. FQDN and domain are only
// written to the global config unit and stay empty if this unit is missing.
func FromUnits(units []velerov1.Backup) (BackupState, error) {
	if len(units) == 0 {
		return BackupState{}, errors.New("cannot rebuild the backup state without units")
	}

	backupState, err := fromCommonUnitMetadata(units[0])
	if err != nil {
		return BackupState{}, fmt.Errorf("rebuild backup state from unit %q: %w", units[0].Name, err)
	}

	for _, unit := range units {
		if backupv1.UnitType(unit.Labels[backupv1.BackupTypeLabelKey]) == backupv1.UnitTypeGlobalConfig {
			backupState.Fqdn = unit.Annotations[backupv1.FQDNAnnotationKey]
			backupState.Domain = unit.Annotations[backupv1.DomainAnnotationKey]
			break
		}
	}

	return backupState, nil
}

func fromCommonUnitMetadata(unit velerov1.Backup) (BackupState, error) {
	name := unit.Annotations[backupv1.BackupAnnotationKey]
	if name == "" {
		return BackupState{}, fmt.Errorf("annotation %q is missing", backupv1.BackupAnnotationKey)
	}

	unitsJson, ok := unit.Annotations[backupv1.UnitsAnnotationKey]
	if !ok {
		return BackupState{}, fmt.Errorf("annotation %q is missing", backupv1.UnitsAnnotationKey)
	}
	var units []backupv1.UnitIdentifier
	if err := json.Unmarshal([]byte(unitsJson), &units); err != nil {
		return BackupState{}, fmt.Errorf("unmarshal annotation %q: %w", backupv1.UnitsAnnotationKey, err)
	}

	// The following annotations are only written if they are not empty.
	v2Dogus, err := unmarshalOptionalAnnotation[[]backupv1.DoguVersion](unit.Annotations, backupv1.InstalledDogusV2AnnotationKey)
	if err != nil {
		return BackupState{}, err
	}
	v3Dogus, err := unmarshalOptionalAnnotation[[]backupv1.DoguVersion](unit.Annotations, backupv1.InstalledDogusV3AnnotationKey)
	if err != nil {
		return BackupState{}, err
	}
	components, err := unmarshalOptionalAnnotation[[]backupv1.ComponentVersion](unit.Annotations, backupv1.ComponentsAnnotationKey)
	if err != nil {
		return BackupState{}, err
	}

	return BackupState{
		Name:             name,
		Coverage:         backupv1.BackupCoverage(unit.Labels[backupv1.BackupCoverageLabelKey]),
		BlueprintId:      unit.Annotations[backupv1.BlueprintIDAnnotationKey],
		Units:            units,
		InstalledDogusV2: v2Dogus,
		InstalledDogusV3: v3Dogus,
		Components:       components,
	}, nil
}

// unmarshalOptionalAnnotation unmarshals the JSON value of the annotation. A missing annotation results in the
// zero value of T.
func unmarshalOptionalAnnotation[T any](annotations map[string]string, key string) (T, error) {
	var value T
	raw, ok := annotations[key]
	if !ok {
		return value, nil
	}
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return value, fmt.Errorf("unmarshal annotation %q: %w", key, err)
	}
	return value, nil
}
