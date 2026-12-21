package state

import (
	"testing"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
)

func newUnit(name string, unitType backupv1.UnitType, annotations map[string]string) velerov1.Backup {
	return velerov1.Backup{
		Name: name,
		Labels: map[string]string{
			backupv1.BackupLabelKey:         "backup",
			backupv1.BackupTypeLabelKey:     string(unitType),
			backupv1.BackupCoverageLabelKey: string(backupv1.BackupCoverageFull),
		},
		Annotations: annotations}
}

func commonAnnotations() map[string]string {
	return map[string]string{
		backupv1.BackupAnnotationKey: "backup",
		backupv1.UnitsAnnotationKey:  `[{"type":"dogu","name":"ldap"},{"type":"global-config"}]`,
	}
}

func TestFromUnits(t *testing.T) {
	t.Run("rebuild the common state from the first unit", func(t *testing.T) {
		annotations := commonAnnotations()
		annotations[backupv1.BlueprintIDAnnotationKey] = "blueprint"
		annotations[backupv1.InstalledDogusV3AnnotationKey] = `[{"name":"ldap","version":"1.2.3"}]`
		annotations[backupv1.InstalledDogusV2AnnotationKey] = `[{"name":"cas","version":"4.5.6"}]`
		annotations[backupv1.ComponentsAnnotationKey] = `[{"name":"k8s-loki","version":"7.8.9"}]`

		backupState, err := FromUnits([]velerov1.Backup{newUnit("backup-ldap", backupv1.UnitTypeDogu, annotations)})

		require.NoError(t, err)
		assert.Equal(t, BackupState{
			Name:        "backup",
			Coverage:    backupv1.BackupCoverageFull,
			BlueprintId: "blueprint",
			Units: []backupv1.UnitIdentifier{
				{Type: backupv1.UnitTypeDogu, Name: "ldap"},
				{Type: backupv1.UnitTypeGlobalConfig},
			},
			InstalledDogusV2: []backupv1.DoguVersion{{Name: "cas", Version: "4.5.6"}},
			InstalledDogusV3: []backupv1.DoguVersion{{Name: "ldap", Version: "1.2.3"}},
			Components:       []backupv1.ComponentVersion{{Name: "k8s-loki", Version: "7.8.9"}},
		}, backupState)
	})

	t.Run("take fqdn and domain from the global config unit", func(t *testing.T) {
		globalConfigAnnotations := commonAnnotations()
		globalConfigAnnotations[backupv1.FQDNAnnotationKey] = "ces.example.com"
		globalConfigAnnotations[backupv1.DomainAnnotationKey] = "example.com"
		units := []velerov1.Backup{
			newUnit("backup-ldap", backupv1.UnitTypeDogu, commonAnnotations()),
			newUnit("backup-global-config", backupv1.UnitTypeGlobalConfig, globalConfigAnnotations),
		}

		backupState, err := FromUnits(units)

		require.NoError(t, err)
		assert.Equal(t, "ces.example.com", backupState.Fqdn)
		assert.Equal(t, "example.com", backupState.Domain)
	})

	t.Run("leave fqdn and domain empty without the global config unit", func(t *testing.T) {
		backupState, err := FromUnits([]velerov1.Backup{newUnit("backup-ldap", backupv1.UnitTypeDogu, commonAnnotations())})

		require.NoError(t, err)
		assert.Empty(t, backupState.Fqdn)
		assert.Empty(t, backupState.Domain)
		assert.Len(t, backupState.Units, 2, "the expected units must still contain the missing global config unit")
	})

	t.Run("leave optional fields empty if their annotations are missing", func(t *testing.T) {
		backupState, err := FromUnits([]velerov1.Backup{newUnit("backup-ldap", backupv1.UnitTypeDogu, commonAnnotations())})

		require.NoError(t, err)
		assert.Empty(t, backupState.BlueprintId)
		assert.Nil(t, backupState.InstalledDogusV2)
		assert.Nil(t, backupState.InstalledDogusV3)
		assert.Nil(t, backupState.Components)
	})

	t.Run("fail without units", func(t *testing.T) {
		_, err := FromUnits(nil)

		assert.ErrorContains(t, err, "without units")
	})

	t.Run("fail on invalid annotations", func(t *testing.T) {
		tests := []struct {
			name        string
			modify      func(annotations map[string]string)
			expectedErr string
		}{
			{
				name:        "missing backup name",
				modify:      func(annotations map[string]string) { delete(annotations, backupv1.BackupAnnotationKey) },
				expectedErr: `annotation "k8s.cloudogu.com/backup" is missing`,
			},
			{
				name:        "missing units",
				modify:      func(annotations map[string]string) { delete(annotations, backupv1.UnitsAnnotationKey) },
				expectedErr: `annotation "k8s.cloudogu.com/backup-units" is missing`,
			},
			{
				name:        "invalid units",
				modify:      func(annotations map[string]string) { annotations[backupv1.UnitsAnnotationKey] = "{" },
				expectedErr: `unmarshal annotation "k8s.cloudogu.com/backup-units"`,
			},
			{
				name:        "invalid v2 dogus",
				modify:      func(annotations map[string]string) { annotations[backupv1.InstalledDogusV2AnnotationKey] = "{" },
				expectedErr: `unmarshal annotation "k8s.cloudogu.com/backup-installed-dogus-v2"`,
			},
			{
				name:        "invalid v3 dogus",
				modify:      func(annotations map[string]string) { annotations[backupv1.InstalledDogusV3AnnotationKey] = "{" },
				expectedErr: `unmarshal annotation "k8s.cloudogu.com/backup-installed-dogus-v3"`,
			},
			{
				name:        "invalid components",
				modify:      func(annotations map[string]string) { annotations[backupv1.ComponentsAnnotationKey] = "{" },
				expectedErr: `unmarshal annotation "k8s.cloudogu.com/backup-components"`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				annotations := commonAnnotations()
				tt.modify(annotations)

				_, err := FromUnits([]velerov1.Backup{newUnit("backup-ldap", backupv1.UnitTypeDogu, annotations)})

				require.Error(t, err)
				assert.ErrorContains(t, err, `rebuild backup state from unit "backup-ldap"`)
				assert.ErrorContains(t, err, tt.expectedErr)
			})
		}
	})
}
