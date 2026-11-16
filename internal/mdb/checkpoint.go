package mdb

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// CheckpointInfo is what the liz schema says about one checkpoint id: the
// pieces needed to read a Redis `checkpoint:<id>` value.
type CheckpointInfo struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`       // display_name, else name
	Measure    string `json:"measure"`    // unit, often empty
	Convert    string `json:"convert"`    // convert_expression (x = device reading)
	DeviceID   int64  `json:"deviceId"`   // 0 when the checkpoint has no device
	DeviceName string `json:"deviceName"` // device.name, empty if the row is gone
}

const lookupChunk = 500

// LookupCheckpoints reads the checkpoint rows for ids. Ids that have no row are
// simply absent from the result.
func (m *Manager) LookupCheckpoints(ctx context.Context, id string, ids []int64) ([]CheckpointInfo, error) {
	db, err := m.DB(id)
	if err != nil {
		return nil, err
	}
	out := []CheckpointInfo{}
	for start := 0; start < len(ids); start += lookupChunk {
		end := start + lookupChunk
		if end > len(ids) {
			end = len(ids)
		}
		part, err := lookupChunkRows(ctx, db, ids[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, part...)
	}
	return out, nil
}

func lookupChunkRows(ctx context.Context, db *sql.DB, ids []int64) ([]CheckpointInfo, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := make([]any, len(ids))
	for i, v := range ids {
		args[i] = v
	}
	q := "SELECT c.id, COALESCE(NULLIF(c.display_name,''), c.name, ''), COALESCE(c.measure,''), " +
		"COALESCE(c.convert_expression,''), COALESCE(c.device_id,0), COALESCE(d.name,'') " +
		"FROM checkpoint c LEFT JOIN device d ON d.id = c.device_id " +
		"WHERE c.id IN (?" + strings.Repeat(",?", len(ids)-1) + ")"
	rows, err := db.QueryContext(qctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckpointInfo
	for rows.Next() {
		var c CheckpointInfo
		if err := rows.Scan(&c.ID, &c.Name, &c.Measure, &c.Convert, &c.DeviceID, &c.DeviceName); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
