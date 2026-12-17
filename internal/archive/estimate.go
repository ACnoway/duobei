package archive

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var ErrInsufficientTempSpace = errors.New("insufficient temporary disk space for archive reassembly")

type RestoreEstimate struct {
	SetID              string `json:"setId"`
	BatchID            string `json:"batchId"`
	Format             string `json:"format"`
	PartCount          int    `json:"partCount"`
	DownloadBytes      int64  `json:"downloadBytes"`
	RequiredTempBytes  int64  `json:"requiredTempBytes"`
	AvailableTempBytes int64  `json:"availableTempBytes"`
	Sufficient         bool   `json:"sufficient"`
}

// EstimateRestoreBudget inspects manifest.json and checks download + temporary scratch space requirements
// before starting an offline archive restore.
func EstimateRestoreBudget(setDir string, availableTempBytes int64) (*RestoreEstimate, error) {
	manifestPath := filepath.Join(setDir, "manifest.json")
	st, err := os.Stat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read manifest stat: %w", err)
	}
	if st.Size() > maxManifestBytes {
		return nil, errors.New("manifest exceeds size limit")
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}

	var total int64
	for _, p := range m.Parts {
		total += p.Bytes
	}
	// Conservative scratch requirement: restic_tar unpacks full repo + restores tree (~2x), compressed tar (~1.5x).
	reqTemp := total + total/2
	if m.Format == FormatResticTar {
		reqTemp = total * 2
	}
	if reqTemp < 1<<20 {
		reqTemp = 1 << 20 // minimum 1 MiB safety buffer
	}

	sufficient := availableTempBytes <= 0 || availableTempBytes >= reqTemp
	return &RestoreEstimate{
		SetID:              m.SetID,
		BatchID:            m.BatchID,
		Format:             m.Format,
		PartCount:          len(m.Parts),
		DownloadBytes:      total,
		RequiredTempBytes:  reqTemp,
		AvailableTempBytes: availableTempBytes,
		Sufficient:         sufficient,
	}, nil
}
