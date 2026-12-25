package store

import (
	"context"
	"database/sql"
	"testing"
)

func TestCaptureClockMigrationDisarmsLegacyFlows(t *testing.T) {
	ctx := context.Background()
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Version == 8 {
			_, err = conn.Exec(`INSERT INTO users(id,login,password_hash) VALUES('u','admin','h');
				INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES('n','u','local',X'01','{}');
				INSERT INTO flows(id,owner_id,name,enabled) VALUES('f','u','test',1);
				INSERT INTO flow_versions VALUES('f',1,'d',0,'u');
				UPDATE flows SET active_rev=1;
				INSERT INTO flow_steps VALUES('f',1,'s','capture','n',NULL,NULL,'{}');
				INSERT INTO step_schedules VALUES('f',1,'s','{"trigger":"interval","seconds":60}',1000,900);
				INSERT INTO system_state VALUES(1,1,'recovery',1);`)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := conn.ExecContext(ctx, m.SQL); err != nil {
			t.Fatal(err)
		}
		if m.Version == 8 {
			break
		}
	}
	var safe bool
	err = conn.QueryRow(`SELECT enabled=0 AND next_at IS NULL AND cursor_at=900 AND paused=1
		AND defaults_json='{}' AND json_extract(rule_json,'$.seconds')=60
		FROM flows JOIN flow_versions ON flow_versions.flow_id=flows.id JOIN step_schedules USING(flow_id,rev) CROSS JOIN system_state`).Scan(&safe)
	if err != nil || !safe {
		t.Fatalf("unsafe migration: %v", err)
	}

	// After review on v8/v9, neither an active capture nor an immediate
	// branch may be rearmed, postponed or disabled by the copy-clock upgrade.
	if _, err := conn.Exec(`UPDATE flows SET enabled=1;
		UPDATE step_schedules SET next_at=2000;
		INSERT INTO flow_steps VALUES('f',1,'copy','replicate','n',NULL,NULL,'{}');
		INSERT INTO step_schedules(flow_id,rev,step_id,rule_json) VALUES('f',1,'copy','{"trigger":"on_success"}');`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Version == 9 || m.Version == 10 {
			if _, err := conn.Exec(m.SQL); err != nil {
				t.Fatal(err)
			}
		}
	}
	err = conn.QueryRow(`SELECT enabled=1 AND a.armed_at IS NULL AND a.next_at=2000 AND a.cursor_at=900
		AND b.armed_at IS NULL AND b.next_at IS NULL AND b.cursor_at IS NULL
		FROM flows f JOIN step_schedules a ON a.flow_id=f.id JOIN step_schedules b ON b.flow_id=f.id
		WHERE a.step_id='s' AND b.step_id='copy'`).Scan(&safe)
	if err != nil || !safe {
		t.Fatalf("existing schedules changed on v10 upgrade: %v", err)
	}
	if _, err := conn.Exec(`UPDATE flow_versions SET defaults_json='{"retries":3}';
        INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e','u','node_local','n','{}');
        INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('src','e','src','src','managed'),('dst','e','dst','dst','managed');
        INSERT INTO batches(id,flow_id,captured_at,complete,provenance) VALUES('b','f',1,1,'captured');
        INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES('p','b','src','restic','aaaaaaaa','verified_upload');
        INSERT INTO deliveries(flow_id,rev,step_id,target_id,batch_id,state,required,source_replica_id) VALUES('f',1,'copy','dst','b','failed',1,'p');`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Version == 11 {
			if _, err := conn.Exec(m.SQL); err != nil {
				t.Fatal(err)
			}
		}
	}
	err = conn.QueryRow(`SELECT retry_count=0 AND retry_at IS NULL AND state='failed' AND required=1 AND source_replica_id='p' FROM deliveries`).Scan(&safe)
	if err != nil || !safe {
		t.Fatalf("v11 changed or armed an existing failure: %v", err)
	}
}
