# -*- mode: tcl -*-
#
# ess_configs-1_0.tm
#
# Configuration library for ESS - provides persistent storage and retrieval
# of experiment configurations ("snapshots" of system/protocol/variant setups).
#
# Key concepts:
#   - Configs belong to exactly one Project
#   - Configs include file_template for datafile naming
#   - Configs can be "loaded" (setup only) or "run" (setup + file + start)
#
# This module is loaded by the configs subprocess and provides:
#   - SQLite database for config storage
#   - CRUD operations (save, load, run, list, get, update, delete)
#   - Tag-based filtering
#   - Usage tracking
#   - Cross-rig export/import
#   - Datapoint publishing for reactive UIs
#

package require sqlite3
package require dlsh
package require tcljson
package require yajltcl
package provide ess_configs 1.0

namespace eval ess::configs {
    
    #=========================================================================
    # Module State
    #=========================================================================
    
    variable db ""              ;# SQLite database command
    variable db_path ""         ;# Path to database file
    variable initialized 0      ;# Whether init has been called
    
    # Current schema version - increment when schema changes incompatibly
    # Version 3: Project-based configs/queues structure (Feb 2026)
    variable SCHEMA_VERSION 3

    # Auto-push: project name -> clock seconds of its last local edit, for
    # every project with edits not yet on the registry. Per project, not one
    # flag: a single flag pushed whichever project was ACTIVE when it fired,
    # so editing A and switching to B within the settle window pushed B and
    # dropped A's edits.
    variable auto_push_pending [dict create]

    # Pending pushes the auto-push must not send yet: project -> {reason
    # until}. "conflict" (until 0) = the registry has a newer push from
    # another rig, so pushing would overwrite it; held until a push or
    # pull resolves it. "retry" = the registry was unreachable; try again
    # at clock seconds `until` instead of every tick.
    variable auto_push_hold [dict create]

    # Loading guard: prevents concurrent config loads
    variable loading 0
    variable pending_load_info ""   ;# dict with config id/name for post-load bookkeeping
    
    #=========================================================================
    # Initialization
    #=========================================================================
    
    proc get_db {} {
        variable db
        return $db
    }

    # Mark a project as locally modified and schedule its auto-push.
    # project defaults to the active one; ess/registry/sync_status describes
    # only the active project, so an edit elsewhere leaves the light alone.
    proc mark_modified {{project ""}} {
        variable auto_push_pending
        variable active_project
        if {$project eq ""} { set project $active_project }
        if {$project eq ""} { return }
        dict set auto_push_pending $project [clock seconds]
        if {$project eq $active_project} {
            # more edits do not resolve a conflict
            dservSet ess/registry/sync_status [expr {
                [auto_push_held $project] eq "conflict" ? "conflict" : "modified"}]
        }
    }

    # Why project's push is held: "conflict", "retry" or "" (not held).
    # An expired retry hold is dropped here.
    proc auto_push_held {project} {
        variable auto_push_hold
        if {![dict exists $auto_push_hold $project]} { return "" }
        lassign [dict get $auto_push_hold $project] reason until
        if {$reason eq "retry" && [clock seconds] >= $until} {
            dict unset auto_push_hold $project
            return ""
        }
        return $reason
    }

    proc auto_push_hold {project reason {until 0}} {
        variable auto_push_hold
        # ::list -- this namespace's own `list` is the config lister
        dict set auto_push_hold $project [::list $reason $until]
    }

    proc auto_push_release {project} {
        variable auto_push_hold
        dict unset auto_push_hold $project
    }

    # Projects whose last edit is at least settle_seconds old (called by
    # the configsconf auto-push timer)
    proc auto_push_due {{settle_seconds 3}} {
        variable auto_push_pending
        set now [clock seconds]
        set due {}
        dict for {project t} $auto_push_pending {
            if {$now - $t >= $settle_seconds} { lappend due $project }
        }
        return $due
    }

    proc auto_push_is_pending {project} {
        variable auto_push_pending
        return [dict exists $auto_push_pending $project]
    }

    # Forget a project's pending push: after a push, or a pull that
    # replaced the local edits
    proc auto_push_clear {project} {
        variable auto_push_pending
        dict unset auto_push_pending $project
        auto_push_release $project
    }

    # A push or pull of project succeeded: local and registry now agree
    proc note_synced {project} {
        variable active_project
        auto_push_clear $project
        if {$project eq $active_project} {
            dservSet ess/registry/sync_status "synced"
        }
    }

    proc init {path} {
        variable db
        variable db_path
        variable initialized
        variable SCHEMA_VERSION
        
        if {$initialized} {
            log warning "ess::configs already initialized"
            return
        }
        
        set db_path $path
        
	# Check if database exists and has outdated schema
        if {[file exists $path]} {
            sqlite3 configdb_check $path
            set db_version [configdb_check eval {PRAGMA user_version}]
            set has_tables [configdb_check eval {SELECT count(*) FROM sqlite_master WHERE type='table'}]
            configdb_check close
            
            if {$db_version < $SCHEMA_VERSION && $has_tables > 0} {
                log info "Database schema version $db_version is outdated (current: $SCHEMA_VERSION), resetting database"
                file delete $path
                # Also delete WAL and SHM files if they exist
                catch { file delete "${path}-wal" }
                catch { file delete "${path}-shm" }
            }
        }
        
        sqlite3 configdb $path
        set db "configdb"
        
        configdb eval { PRAGMA journal_mode=WAL }
        configdb eval { PRAGMA busy_timeout=5000 }
        configdb eval { PRAGMA foreign_keys=ON }
        
        init_schema
        
        set initialized 1
        log info "ess::configs initialized: $path (schema v$SCHEMA_VERSION)"
    }
    
    proc init_schema {} {
        variable SCHEMA_VERSION
        
        configdb eval {
            -- Projects table
            CREATE TABLE IF NOT EXISTS projects (
                id INTEGER PRIMARY KEY,
                name TEXT UNIQUE NOT NULL,
                description TEXT DEFAULT '',
                systems TEXT DEFAULT '[]',
                registry_url TEXT DEFAULT '',
                last_sync_at INTEGER,
                created_at INTEGER DEFAULT (strftime('%s', 'now')),
                updated_at INTEGER DEFAULT (strftime('%s', 'now'))
            );
            
            -- Configs table - belongs to exactly one project
            CREATE TABLE IF NOT EXISTS configs (
                id INTEGER PRIMARY KEY,
                project_id INTEGER NOT NULL REFERENCES projects(id),
                
                name TEXT NOT NULL,
                description TEXT DEFAULT '',
                
                -- ESS setup fields
                script_source TEXT DEFAULT '',
                system TEXT NOT NULL,
                protocol TEXT NOT NULL,
                variant TEXT NOT NULL,
                subject TEXT DEFAULT '',
                variant_args TEXT DEFAULT '{}',
                params TEXT DEFAULT '{}',
                
                -- File naming template
                file_template TEXT DEFAULT '',
                
                -- Metadata
                tags TEXT DEFAULT '[]',
                created_by TEXT DEFAULT '',
                created_at INTEGER DEFAULT (strftime('%s', 'now')),
                updated_at INTEGER DEFAULT (strftime('%s', 'now')),
                last_used_at INTEGER,
                use_count INTEGER DEFAULT 0,
                archived INTEGER DEFAULT 0,
                
                -- Unique name within project for active configs
                UNIQUE(project_id, name) 
            );
            
            CREATE INDEX IF NOT EXISTS idx_configs_project ON configs(project_id);
            CREATE INDEX IF NOT EXISTS idx_configs_system ON configs(system, protocol, variant);
            CREATE INDEX IF NOT EXISTS idx_configs_archived ON configs(archived);
            
            -- Queues table - belongs to exactly one project
            CREATE TABLE IF NOT EXISTS queues (
                id INTEGER PRIMARY KEY,
                project_id INTEGER NOT NULL REFERENCES projects(id),
                
                name TEXT NOT NULL,
                description TEXT DEFAULT '',
                
                auto_start INTEGER DEFAULT 1,
                auto_advance INTEGER DEFAULT 1,
                auto_datafile INTEGER DEFAULT 1,
                
                created_at INTEGER DEFAULT (strftime('%s', 'now')),
                created_by TEXT DEFAULT '',
                updated_at INTEGER DEFAULT (strftime('%s', 'now')),
                
                UNIQUE(project_id, name)
            );
            
            CREATE INDEX IF NOT EXISTS idx_queues_project ON queues(project_id);
            
            -- Queue items - references config by ID
            CREATE TABLE IF NOT EXISTS queue_items (
                id INTEGER PRIMARY KEY,
                queue_id INTEGER NOT NULL REFERENCES queues(id) ON DELETE CASCADE,
                config_id INTEGER NOT NULL REFERENCES configs(id),
                
                position INTEGER NOT NULL,
                repeat_count INTEGER DEFAULT 1,
                pause_after INTEGER DEFAULT 0,
                notes TEXT DEFAULT '',
                
                UNIQUE(queue_id, position)
            );
            
            CREATE INDEX IF NOT EXISTS idx_queue_items_queue ON queue_items(queue_id, position);
            CREATE INDEX IF NOT EXISTS idx_queue_items_config ON queue_items(config_id);

            -- Small key/value store for state that must survive restarts
            -- (e.g. active_project). IF NOT EXISTS lets existing rig
            -- databases pick it up without a schema version bump (a
            -- version bump resets the whole database -- see init).
            CREATE TABLE IF NOT EXISTS app_state (
                key TEXT PRIMARY KEY,
                value TEXT
            );

            -- What each variant's params are (type, kind, live, default),
            -- as ESS last published it on loading that variant. Lets a
            -- config editor describe params of a system that is not
            -- loaded. A cache: rebuilt on every load, safe to lose.
            CREATE TABLE IF NOT EXISTS param_schemas (
                system TEXT NOT NULL,
                protocol TEXT NOT NULL,
                variant TEXT NOT NULL,
                params TEXT NOT NULL,
                updated_at INTEGER DEFAULT (strftime('%s', 'now')),
                PRIMARY KEY (system, protocol, variant)
            );
        }
        
        if {[schema_version] == 0} {
            set_schema_version $SCHEMA_VERSION
        }
    }
    
    proc close {} {
        variable db
        variable initialized
        
        if {$initialized} {
            configdb close
            set initialized 0
        }
    }
    
    #=========================================================================
    # Schema Helpers
    #=========================================================================
    
    proc schema_version {} {
        configdb eval {PRAGMA user_version}
    }
    
    proc set_schema_version {v} {
        configdb eval "PRAGMA user_version = $v"
    }
    
    proc table_exists {table} {
        set count [configdb eval {
            SELECT COUNT(*) FROM sqlite_master 
            WHERE type='table' AND name=:table
        }]
        return [expr {$count > 0}]
    }
    
    #=========================================================================
    # Project Operations
    #=========================================================================
    
    variable active_project ""
    
    proc project_create {name args} {
        set description ""
        set systems {}
        
        foreach {k v} $args {
            switch -- $k {
                -description { set description $v }
                -systems { set systems $v }
            }
        }
        
        set systems_json [tags_to_json $systems]
        
        configdb eval {
            INSERT INTO projects (name, description, systems)
            VALUES (:name, :description, :systems_json)
        }
        
        set id [configdb last_insert_rowid]
        log info "Created project: $name (id=$id)"
        
        publish_projects
        return $id
    }
    
    proc project_get {name} {
        set result ""
        configdb eval {
            SELECT id, name, description, systems, registry_url,
                   last_sync_at, created_at, updated_at
            FROM projects WHERE name = :name
        } row {
            # Count configs and queues
            set config_count [configdb onecolumn {
                SELECT COUNT(*) FROM configs 
                WHERE project_id = :row(id) AND archived = 0
            }]
            set queue_count [configdb onecolumn {
                SELECT COUNT(*) FROM queues WHERE project_id = :row(id)
            }]
            
            set result [dict create \
                id $row(id) \
                name $row(name) \
                description $row(description) \
                systems [json_to_dict $row(systems)] \
                registry_url $row(registry_url) \
                last_sync_at $row(last_sync_at) \
                config_count $config_count \
                queue_count $queue_count \
                created_at $row(created_at) \
                updated_at $row(updated_at)]
        }
        return $result
    }
    
    proc project_list {} {
        set results {}
        configdb eval {
            SELECT id, name, description, systems
            FROM projects ORDER BY name
        } row {
            set config_count [configdb onecolumn {
                SELECT COUNT(*) FROM configs 
                WHERE project_id = :row(id) AND archived = 0
            }]
            set queue_count [configdb onecolumn {
                SELECT COUNT(*) FROM queues WHERE project_id = :row(id)
            }]
            
            lappend results [dict create \
                id $row(id) \
                name $row(name) \
                description $row(description) \
                systems [json_to_dict $row(systems)] \
                config_count $config_count \
                queue_count $queue_count]
        }
        return $results
    }
    
    proc project_update {name args} {
        set id [project_get_id $name]
        
        foreach {k v} $args {
            switch -- $k {
                -description {
                    configdb eval {
                        UPDATE projects SET description = :v, 
                        updated_at = strftime('%s','now') WHERE id = :id
                    }
                }
                -systems {
                    set json [tags_to_json $v]
                    configdb eval {
                        UPDATE projects SET systems = :json,
                        updated_at = strftime('%s','now') WHERE id = :id
                    }
                }
                -name {
                    configdb eval {
                        UPDATE projects SET name = :v,
                        updated_at = strftime('%s','now') WHERE id = :id
                    }
                    set name $v
                }
                -registry_url {
                    configdb eval {
                        UPDATE projects SET registry_url = :v,
                        updated_at = strftime('%s','now') WHERE id = :id
                    }
                }
            }
        }
        
        publish_projects
        return $name
    }

    proc project_delete {name} {
	set id [project_get_id $name]
	
	# Delete in order: queue_items -> queues -> configs -> project
	configdb eval {DELETE FROM queue_items WHERE queue_id IN (SELECT id FROM queues WHERE project_id = :id)}
	configdb eval {DELETE FROM queues WHERE project_id = :id}
	configdb eval {DELETE FROM configs WHERE project_id = :id}
	configdb eval {DELETE FROM projects WHERE id = :id}

	# nothing left to push (and a held push would outlive the project)
	auto_push_clear $name

	# Clear active if this was it
	variable active_project
	if {$active_project eq $name} {
	    set active_project ""
	    dservSet projects/active ""
	}
	
	log info "Deleted project: $name"
	publish_projects
    }
    
    proc project_exists {name} {
        set count [configdb onecolumn {
            SELECT COUNT(*) FROM projects WHERE name = :name
        }]
        return [expr {$count > 0}]
    }
    
    proc project_get_id {name} {
        set id [configdb onecolumn {SELECT id FROM projects WHERE name = :name}]
        if {$id eq ""} {
            error "Project not found: $name"
        }
        return $id
    }
    
    proc project_activate {name} {
        variable active_project
        
        if {$name ne "" && ![project_exists $name]} {
            error "Project not found: $name"
        }
        
        set active_project $name
        dservSet projects/active $name

        # persist so a restart (subprocess or full dserv) restores the
        # same scope instead of silently reverting to "no project"
        configdb eval {
            INSERT OR REPLACE INTO app_state (key, value)
            VALUES ('active_project', :name)
        }

        log info "Activated project: $name"
        publish_configs
        publish_queues
    }

    proc project_deactivate {} {
        project_activate ""
    }

    proc project_active {} {
        variable active_project
        return $active_project
    }

    # Restore the persisted active project at subprocess startup: set the
    # interp variable and the projects/active datapoint but do NOT publish
    # the lists -- the caller runs publish_all right after. A restart used
    # to silently reset active_project to "" while the GUI still held the
    # old projects/active, so publish_configs emitted the cross-project
    # union and the panel appeared to accumulate configs.
    proc restore_active_project {} {
        variable active_project
        set saved [configdb onecolumn {
            SELECT value FROM app_state WHERE key = 'active_project'
        }]
        if {$saved ne "" && [project_exists $saved]} {
            set active_project $saved
        } else {
            # Nothing valid saved (fresh rig, or the saved project was deleted):
            # default to the first project so the GUI lands somewhere sensible,
            # and PERSIST it as the authoritative choice. This lives here (not in
            # the GUI) so it can't race the projects/active subscription and
            # clobber a real selection. "" only when there are no projects at all.
            set active_project [configdb onecolumn {
                SELECT name FROM projects ORDER BY name LIMIT 1
            }]
            if {$active_project ne ""} {
                configdb eval {
                    INSERT OR REPLACE INTO app_state (key, value)
                    VALUES ('active_project', :active_project)
                }
            }
        }
        dservSet projects/active $active_project
        return $active_project
    }
    
    #=========================================================================
    # Config Save Operations
    #=========================================================================
    
    # Save current ESS state as a named config
    proc save_current {name args} {
        variable active_project
        
        # Parse options
        set description ""
        set tags {}
        set created_by ""
        set file_template ""
        set project ""
        
        foreach {key value} $args {
            switch -- $key {
                -description { set description $value }
                -tags        { set tags $value }
                -created_by  { set created_by $value }
                -file_template { set file_template $value }
                -project     { set project $value }
            }
        }
        
        # Determine project
        if {$project eq ""} {
            set project $active_project
        }
        if {$project eq ""} {
            error "No project specified and no active project"
        }
        
        set project_id [project_get_id $project]
        
        if {$created_by eq ""} {
            set created_by [get_current_user]
        }
        
        # Capture current config from ESS
        set script_source [dservGet ess/project]
        set system        [dservGet ess/system]
        set protocol      [dservGet ess/protocol]
        set variant       [dservGet ess/variant]
        set subject       [dservGet ess/subject]
        # a bound participant is not part of a config: store the roster
        # entry ("human") it was bound over
        if {[dservExists ess/participant] && [dservGet ess/participant] ne "" &&
            [dservExists ess/subject_base]} {
            set subject [dservGet ess/subject_base]
        }
        
        if {$system eq ""} {
            error "No system loaded - cannot save config"
        }
        
        # Get variant_args
        set variant_info [dservGet ess/variant_info]
        set variant_args {}
        if {$variant_info ne ""} {
            if {[dict exists $variant_info loader_arg_names] && 
                [dict exists $variant_info loader_args]} {
                set names [dict get $variant_info loader_arg_names]
                set values [dict get $variant_info loader_args]
                foreach n $names v $values {
                    dict set variant_args $n $v
                }
            }
        }
        
        # Get params
        set params [dservGet ess/params]
        if {$params eq ""} {
            set params {}
        }
        
        # Convert to JSON
        set variant_args_json [dict_to_json $variant_args]
        set params_json [dict_to_json $params]
        set tags_json [tags_to_json $tags]
        
        # Check if name exists in this project
        set existing_id [configdb onecolumn { 
            SELECT id FROM configs 
            WHERE project_id = :project_id AND name = :name AND archived = 0
        }]
        
        if {$existing_id ne ""} {
            # Update existing
            configdb eval {
                UPDATE configs SET
                    description = :description,
                    script_source = :script_source,
                    system = :system,
                    protocol = :protocol,
                    variant = :variant,
                    subject = :subject,
                    variant_args = :variant_args_json,
                    params = :params_json,
                    tags = :tags_json,
                    file_template = :file_template,
                    updated_at = strftime('%s', 'now')
                WHERE id = :existing_id
            }
            set config_id $existing_id
            log info "Updated config: $name (id=$config_id)"
        } else {
            # Insert new
            configdb eval {
                INSERT INTO configs 
                    (project_id, name, description, script_source, system, protocol, 
                     variant, subject, variant_args, params, tags, file_template, created_by)
                VALUES 
                    (:project_id, :name, :description, :script_source, :system, :protocol,
                     :variant, :subject, :variant_args_json, :params_json, :tags_json, 
                     :file_template, :created_by)
            }
            set config_id [configdb last_insert_rowid]
            log info "Created config: $name (id=$config_id) in project $project"
        }

        publish_configs
        publish_current_modified
        return $config_id
    }
    
    # Create config from explicit values
    proc create {project name system protocol variant args} {
        set description ""
        set script_source ""
        set subject ""
        set variant_args {}
        set params {}
        set tags {}
        set created_by ""
        set file_template ""
        
        foreach {key value} $args {
            switch -- $key {
                -description   { set description $value }
                -script_source { set script_source $value }
                -subject       { set subject $value }
                -variant_args  { set variant_args $value }
                -params        { set params $value }
                -tags          { set tags $value }
                -created_by    { set created_by $value }
                -file_template { set file_template $value }
            }
        }
        
        set project_id [project_get_id $project]
        
        if {$created_by eq ""} {
            set created_by [get_current_user]
        }
        
        set variant_args_json [dict_to_json $variant_args]
        set params_json [dict_to_json $params]
        set tags_json [tags_to_json $tags]
        
        configdb eval {
            INSERT INTO configs 
                (project_id, name, description, script_source, system, protocol, 
                 variant, subject, variant_args, params, tags, file_template, created_by)
            VALUES 
                (:project_id, :name, :description, :script_source, :system, :protocol,
                 :variant, :subject, :variant_args_json, :params_json, :tags_json,
                 :file_template, :created_by)
        }
        
        set config_id [configdb last_insert_rowid]
        log info "Created config: $name (id=$config_id)"

	mark_modified $project
        publish_configs
        return $config_id
    }
    
    #=========================================================================
    # Config Load and Run Operations
    #=========================================================================
    
    # Why a config may not be loaded right now, or "" when it may. A load
    # tears down and rebuilds the system and the stim, so never while ESS
    # runs or loads, and never under an open data file -- ESS's load_system
    # refuses that last case too, but only after this process has committed
    # to the load (and, for the async path, with nothing ever telling us).
    # Every entry point that loads (load, run, run_single, queue_start)
    # asks here first, so a script, another browser and every button get
    # the same answer.
    proc load_blocker {} {
        variable loading
        if {$loading} {
            return "a config load is already in progress"
        }
        if {[dservExists ess/status]} {
            switch -- [dservGet ess/status] {
                running { return "ESS is running: stop it first" }
                loading { return "ESS is loading: wait for it to finish" }
            }
        }
        if {[dservExists ess/datafile] && [dservGet ess/datafile] ne ""} {
            return "data file [file tail [dservGet ess/datafile]] is open: close it first"
        }
        return ""
    }

    # Load a config into ESS (setup only, no file, no start)
    proc load {name_or_id args} {
        variable loading
        variable pending_load_info

        set project ""
        foreach {k v} $args {
            switch -- $k {
                -project { set project $v }
            }
        }

        set why [load_blocker]
        if {$why ne ""} {
            error "Cannot load a config: $why"
        }

        set config [get $name_or_id -project $project]

        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }

        # Build ESS config dict
        set ess_config [dict create \
            script_source [dict get $config script_source] \
            system        [dict get $config system] \
            protocol      [dict get $config protocol] \
            variant       [dict get $config variant] \
            subject       [dict get $config subject] \
            variant_args  [dict get $config variant_args] \
            params        [dict get $config params]]

        # Set loading guard and store info for post-load bookkeeping
        set loading 1
        set pending_load_info [dict create \
            id [dict get $config id] \
            name [dict get $config name] \
            project_name [dict get $config project_name]]

        log info "Loading config: [dict get $config name]"

        # Use sendNoReply (non-blocking, like essctrl does for load_system)
        # Post-load bookkeeping happens in load_complete via ess/snapshot callback
        if {[catch {sendNoReply ess "::ess::load_config {$ess_config}"} err]} {
            set loading 0
            set pending_load_info ""
            error "Failed to send load_config: $err"
        }

        return [dict get $config name]
    }

    # Called from configsconf.tcl on_ess_snapshot_change when source is "config"
    proc load_complete {} {
        variable loading
        variable pending_load_info

        if {!$loading || $pending_load_info eq ""} {
            return
        }

        set config_id [dict get $pending_load_info id]
        set config_name [dict get $pending_load_info name]
        set project_name [dict get $pending_load_info project_name]

        # Update usage stats
        configdb eval {
            UPDATE configs SET
                use_count = use_count + 1,
                last_used_at = strftime('%s', 'now')
            WHERE id = :config_id
        }

        # Clear loading state first: mark_current measures drift, which it
        # declines to do mid-load
        set loading 0
        set pending_load_info ""

        mark_current $config_id $config_name $project_name

        publish_configs
        log info "Config load complete: $config_name"
    }

    # ESS reported a failed load (ess/load_error, severity error). An async
    # load never gets its snapshot then, so without this the loading flag
    # stayed set and every later load died on "already in progress".
    proc load_failed {} {
        variable loading
        variable pending_load_info
        if {!$loading} return
        set name ""
        if {$pending_load_info ne ""} { set name [dict get $pending_load_info name] }
        log warning "Config load failed: $name"
        load_clear
    }

    # Clear loading state on error (called if snapshot arrives without config source)
    proc load_clear {} {
        variable loading
        variable pending_load_info
        set loading 0
        set pending_load_info ""
    }
    
    # Run a config (load + open file + start)
    proc run {name_or_id args} {
        variable loading

        set project ""
        set auto_start 1

        foreach {k v} $args {
            switch -- $k {
                -project { set project $v }
                -auto_start { set auto_start $v }
            }
        }

        set why [load_blocker]
        if {$why ne ""} {
            error "Cannot run a config: $why"
        }

        set config [get $name_or_id -project $project]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }

        # Run needs synchronous load (file_open depends on load completing)
        # Use load_sync which blocks but includes guards
        load_sync $config

        # Generate and open datafile
        set basename [generate_file_basename $config]
        log info "Opening datafile: $basename"

        if {[catch {send ess "::ess::file_open {$basename}"} result]} {
            error "Failed to open datafile: $result"
        }
        if {$result == 0} {
            error "Datafile already exists: $basename (all suffixes exhausted)"
        } elseif {$result == -1} {
            error "Another datafile is already open"
        } elseif {$result == -2} {
            error "Failed to create datafile: $basename (logger error)"
        } elseif {$result == -4} {
            error "Participant id required: ess::set_participant <id>, then run again"
        }

        # result may be the actual basename used (if suffix was added)
        dservSet configs/datafile $basename

        # Start if requested
        if {$auto_start} {
            log info "Starting ESS"
            if {[catch {send ess "ess::start"} err]} {
                log error "ESS start failed after file open: $err"
                catch {send ess "::ess::file_close"}
                dservSet configs/datafile {}
                error "ESS start failed: $err (datafile closed)"
            }
        }

        return $basename
    }

    # Synchronous load for run/queue paths that need load to complete
    # before proceeding to file_open/start
    proc load_sync {config} {
        variable loading

        set loading 1

        set ess_config [dict create \
            script_source [dict get $config script_source] \
            system        [dict get $config system] \
            protocol      [dict get $config protocol] \
            variant       [dict get $config variant] \
            subject       [dict get $config subject] \
            variant_args  [dict get $config variant_args] \
            params        [dict get $config params]]

        log info "Loading config (sync): [dict get $config name]"

        if {[catch {send ess "::ess::load_config {$ess_config}"} result]} {
            set loading 0
            error "Failed to load config: $result"
        }

        # Do bookkeeping inline since we're synchronous
        set config_id [dict get $config id]
        configdb eval {
            UPDATE configs SET
                use_count = use_count + 1,
                last_used_at = strftime('%s', 'now')
            WHERE id = :config_id
        }

        set loading 0
        mark_current $config_id [dict get $config name] \
            [dict get $config project_name]

        publish_configs

        return $result
    }

    #=========================================================================
    # The current config, and whether the setup has drifted from it
    #
    # A config is a starting point; an operator then tunes -- a live param
    # most of all, since that is what live params are for. Those changes
    # used to die with the session: nothing said the setup no longer
    # matched its config, and nothing in the UI could write them back.
    #
    # Drift is judged per param against what loading the config PRODUCED:
    #   - a param the config stores is compared to the stored value, so an
    #     Edit of the loaded config shows up as drift too;
    #   - a param the config does NOT store (a live param added to the
    #     protocol after the config was saved, typically) is compared to its
    #     value right after the load, i.e. the variant's default.
    # The names that differ are published to configs/current_modified.
    #=========================================================================

    variable current_id ""          ;# id of the config the setup came from
    variable current_baseline {}    ;# ess/params right after it loaded

    proc mark_current {config_id name project_name} {
        variable current_id
        variable current_baseline

        set current_id $config_id
        set current_baseline {}
        catch { set current_baseline [dservGet ess/params] }

        dservSet configs/current [dict_to_json [dict create \
            id      $config_id \
            name    $name \
            project $project_name]]
        publish_current_modified
    }

    proc clear_current {} {
        variable current_id
        variable current_baseline
        set current_id ""
        set current_baseline {}
        dservSet configs/current {}
        dservSet configs/current_modified {}
    }

    # Two param values as the same setting: 8 and 8.0 agree, and so do two
    # lists whose elements agree (a JSON round trip may reformat either).
    proc values_equal {a b} {
        if {$a eq $b} { return 1 }
        if {[string is double -strict $a] && [string is double -strict $b]} {
            return [expr {double($a) == double($b)}]
        }
        if {[catch {llength $a} na] || [catch {llength $b} nb]} { return 0 }
        if {$na != $nb || $na < 2} { return 0 }
        foreach x $a y $b {
            if {![values_equal $x $y]} { return 0 }
        }
        return 1
    }

    # Names of the params whose current value differs from the current config.
    proc current_modified {} {
        variable current_id
        variable current_baseline

        if {$current_id eq ""} { return {} }
        set config [get $current_id]
        if {$config eq ""} { return {} }
        set stored [dict get $config params]

        set now {}
        catch { set now [dservGet ess/params] }

        set changed {}
        dict for {k v} $now {
            if {[dict exists $stored $k]} {
                set ref [dict get $stored $k]
            } elseif {[dict exists $current_baseline $k]} {
                set ref [dict get $current_baseline $k]
            } else {
                continue
            }
            if {![values_equal $v $ref]} { lappend changed $k }
        }
        return [lsort $changed]
    }

    proc publish_current_modified {} {
        variable loading
        # mid-load, ess/params churns through defaults on its way to the
        # config's values; load_complete/load_sync publish once it settles
        if {$loading} return
        set changed {}
        catch { set changed [current_modified] }
        dservSet configs/current_modified [tags_to_json $changed]
    }

    #=========================================================================
    # Param schemas: what a variant's params are, cached from ESS
    #=========================================================================

    # Store an ess/param_schema value (see ::ess::param_schema)
    proc schema_store {schema} {
        if {[catch {
            set system   [dict get $schema system]
            set protocol [dict get $schema protocol]
            set variant  [dict get $schema variant]
            set params   [dict get $schema params]
        }]} {
            return 0
        }
        if {$system eq "" || $protocol eq "" || $variant eq ""} { return 0 }
        configdb eval {
            INSERT OR REPLACE INTO param_schemas
                (system, protocol, variant, params, updated_at)
            VALUES (:system, :protocol, :variant, :params, strftime('%s', 'now'))
        }
        return 1
    }

    # The cached schema for a variant: {exact 1 params ...}. A variant never
    # loaded here borrows a sibling's (same protocol, so the same params,
    # types and live flags -- only the defaults may differ), marked exact 0.
    # "" when the protocol has never been loaded on this rig.
    proc schema_get {system protocol variant} {
        set params [configdb onecolumn {
            SELECT params FROM param_schemas
            WHERE system = :system AND protocol = :protocol AND variant = :variant
        }]
        if {$params ne ""} {
            return [dict create exact 1 params $params]
        }
        set params [configdb onecolumn {
            SELECT params FROM param_schemas
            WHERE system = :system AND protocol = :protocol
            ORDER BY updated_at DESC LIMIT 1
        }]
        if {$params ne ""} {
            return [dict create exact 0 params $params]
        }
        return ""
    }

    # One config, everything a config editor needs, as JSON. All values go
    # out as strings: the schema says what type a param is.
    #   {id, name, project, description, subject, file_template, system,
    #    protocol, variant, use_count, last_used_at, updated_at,
    #    tags: [..], params: {..}, variant_args: {..},
    #    schema: null | {exact: bool, params: {name: {default, kind, type, live}}}}
    proc detail_json {name_or_id args} {
        set config [get $name_or_id {*}$args]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }
        set o [yajl create #auto]
        $o map_open
        foreach k {id name project_name description subject file_template
                   system protocol variant use_count last_used_at
                   created_by created_at updated_at} {
            set key [expr {$k eq "project_name" ? "project" : $k}]
            $o string $key string [dict get $config $k]
        }
        $o string tags array_open
        foreach t [dict get $config tags] { $o string $t }
        $o array_close
        foreach k {params variant_args} {
            $o string $k map_open
            dict for {pk pv} [dict get $config $k] { $o string $pk string $pv }
            $o map_close
        }
        set schema [schema_get [dict get $config system] \
                        [dict get $config protocol] [dict get $config variant]]
        $o string schema
        schema_to_yajl $o $schema
        $o map_close
        set result [$o get]
        $o delete
        return $result
    }

    # Emit a schema_get result as a JSON value on yajl object $o:
    # null, or {exact: bool, params: {name: {default, kind, type, live}}}
    proc schema_to_yajl {o schema} {
        if {$schema eq ""} {
            $o null
            return
        }
        $o map_open
        $o string exact bool [dict get $schema exact]
        $o string params map_open
        dict for {pn info} [dict get $schema params] {
            $o string $pn map_open
            foreach f {default kind type live} {
                $o string $f string [expr {[dict exists $info $f] ? [dict get $info $f] : ""}]
            }
            $o map_close
        }
        $o map_close
        $o map_close
    }

    #=========================================================================
    # Bulk: one param across several configs
    #=========================================================================

    # Several configs at once, for a bulk edit's preview or a comparison:
    #   {configs: [{name, system, protocol, variant, subject,
    #               params: {..}, variant_args: {..}}],
    #    schemas: {"sys/proto/variant": {exact, params: {..}} | null}}
    # Unknown names are left out rather than failing the lot.
    proc bulk_json {names args} {
        set o [yajl create #auto]
        $o map_open
        $o string configs array_open
        set schemas [dict create]
        foreach n $names {
            set config [get $n {*}$args]
            if {$config eq ""} continue
            $o map_open
            foreach k {name system protocol variant subject} {
                $o string $k string [dict get $config $k]
            }
            foreach k {params variant_args} {
                $o string $k map_open
                dict for {pk pv} [dict get $config $k] { $o string $pk string $pv }
                $o map_close
            }
            $o map_close
            set key "[dict get $config system]/[dict get $config protocol]/[dict get $config variant]"
            if {![dict exists $schemas $key]} {
                dict set schemas $key [schema_get [dict get $config system] \
                    [dict get $config protocol] [dict get $config variant]]
            }
        }
        $o array_close
        $o string schemas map_open
        dict for {key schema} $schemas {
            $o string $key
            schema_to_yajl $o $schema
        }
        $o map_close
        $o map_close
        set result [$o get]
        $o delete
        return $result
    }

    # Store one param's value in several configs -- or, with -unset 1, stop
    # storing it, so each loads at its variant's default. All or nothing:
    # an unknown config name fails the whole call before anything changes.
    # Returns the number of configs whose stored params actually changed.
    #
    # Usage: set_param_bulk {name ...} param value ?-unset 0|1? ?-project p?
    proc set_param_bulk {names param value args} {
        set unset 0
        set get_args {}
        foreach {k v} $args {
            switch -- $k {
                -unset   { set unset [string is true -strict $v] }
                -project { lappend get_args -project $v }
                default  { error "unknown option: $k" }
            }
        }
        if {$param eq ""} { error "No param named" }
        if {!$unset && $value eq ""} {
            error "Empty value for $param: use -unset 1 to stop storing it"
        }

        set targets {}
        foreach n $names {
            set config [get $n {*}$get_args]
            if {$config eq ""} { error "Config not found: $n" }
            lappend targets $config
        }

        set changed 0
        configdb transaction {
            foreach config $targets {
                set params [dict get $config params]
                if {$unset} {
                    if {![dict exists $params $param]} continue
                    dict unset params $param
                } else {
                    if {[dict exists $params $param] &&
                        [values_equal [dict get $params $param] $value]} continue
                    dict set params $param $value
                }
                set json [dict_to_json $params]
                set id [dict get $config id]
                configdb eval {
                    UPDATE configs SET params = :json,
                    updated_at = strftime('%s','now') WHERE id = :id
                }
                incr changed
            }
        }
        set what [expr {$unset ? "unset $param" : "set $param=$value"}]
        log info "Bulk $what on $changed of [llength $targets] configs"

        if {$changed} {
            foreach config $targets { mark_modified [dict get $config project_name] }
            publish_configs
            publish_current_modified
        }
        return $changed
    }

    # The loaded variant's args, as a dict, from ess/variant_info
    proc current_variant_args {} {
        set variant_args {}
        set variant_info ""
        catch { set variant_info [dservGet ess/variant_info] }
        if {$variant_info ne "" &&
            [dict exists $variant_info loader_arg_names] &&
            [dict exists $variant_info loader_args]} {
            foreach n [dict get $variant_info loader_arg_names] \
                    v [dict get $variant_info loader_args] {
                dict set variant_args $n $v
            }
        }
        return $variant_args
    }

    # Write the running setup's params and variant args into an existing
    # config, leaving its name, description, subject, tags and file
    # template alone (save_current, given an existing name, blanks those).
    # The config must be for the system/protocol/variant that is loaded:
    # another variant's params would not mean the same thing.
    #
    # Usage: update_from_current name ?-project proj?
    proc update_from_current {name_or_id args} {
        set project ""
        foreach {k v} $args {
            switch -- $k {
                -project { set project $v }
                default  { error "unknown option: $k" }
            }
        }

        set config [get $name_or_id -project $project]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }

        set system   [dservGet ess/system]
        set protocol [dservGet ess/protocol]
        set variant  [dservGet ess/variant]
        if {$system eq ""} {
            error "No system loaded - nothing to update from"
        }
        # ::list -- a bare `list` here is ess::configs::list, which joined
        # every config in the project into this message
        set want [join [::list [dict get $config system] \
                               [dict get $config protocol] \
                               [dict get $config variant]] /]
        set have "$system/$protocol/$variant"
        if {$want ne $have} {
            error "Config [dict get $config name] is for $want, but $have is loaded"
        }

        set params [dservGet ess/params]
        if {$params eq ""} { set params {} }
        set params_json       [dict_to_json $params]
        set variant_args_json [dict_to_json [current_variant_args]]

        set config_id [dict get $config id]
        configdb eval {
            UPDATE configs SET
                params       = :params_json,
                variant_args = :variant_args_json,
                updated_at   = strftime('%s', 'now')
            WHERE id = :config_id
        }
        log info "Updated config from current settings: [dict get $config name]"

        # the setup now IS this config
        mark_current $config_id [dict get $config name] \
            [dict get $config project_name]

        mark_modified [dict get $config project_name]
        publish_configs
        return $config_id
    }
    
    # The subject a datafile for this config is named after. Called AFTER the
    # config is loaded, so ESS already holds the answer: the config's subject,
    # resolved to the bound participant when that subject is a class
    # ("human"), or whatever was current if the config names none. The
    # config's own field is only the fallback for an ESS that cannot say.
    proc effective_subject {config} {
        set subject ""
        catch { set subject [send ess {set ::ess::subject_id}] }
        if {$subject eq ""} { set subject [dict get $config subject] }
        if {$subject eq ""} { set subject "unknown" }
        return $subject
    }

    # Generate filename from config's template
    proc generate_file_basename {config} {
        set template [dict get $config file_template]
        
        # If empty, use ESS default
        if {$template eq ""} {
            set template "{subject}_{system}_{protocol}_{date_short}{time}"
        }
        
        # Get values
        set subject [effective_subject $config]
        
        set system [dict get $config system]
        set protocol [dict get $config protocol]
        set variant [dict get $config variant]
        set config_name [dict get $config name]
        set project_name [dict get $config project_name]
        
        # Timestamps
        set now [clock seconds]
        set date [clock format $now -format "%Y%m%d"]
        set date_short [clock format $now -format "%y%m%d"]
        set time [clock format $now -format "%H%M%S"]
        set time_short [clock format $now -format "%H%M"]
        
        # Clean for filename
        set config_clean [regsub -all {[^a-zA-Z0-9_-]} $config_name "_"]
        set subject_clean [regsub -all {[^a-zA-Z0-9_-]} $subject "_"]
        set project_clean [regsub -all {[^a-zA-Z0-9_-]} $project_name "_"]

        # Substitution map
        set subst_map     "{{subject}}    $subject_clean \
    		     	   {{system}}     $system \
			   {{protocol}}   $protocol \
			   {{variant}}    $variant \
			   {{config}}     $config_clean \
			   {{project}}    $project_clean \
			   {{date}}       $date \
			   {{date_short}} $date_short \
			   {{time}}       $time \
			   {{time_short}} $time_short \
			   {{timestamp}}  $now"
		       
	set name [string map $subst_map $template]
        return $name
    }

    
    #=========================================================================
    # Config Query Operations
    #=========================================================================
    
    proc get {name_or_id args} {
        variable active_project
        
        set project ""
        foreach {k v} $args {
            switch -- $k {
                -project { set project $v }
            }
        }
        
        # Build query based on whether we have ID or name
        if {[string is integer $name_or_id]} {
            set where_clause "c.id = :name_or_id"
        } else {
            # Name lookup - need project context
            if {$project eq ""} {
                set project $active_project
            }
            if {$project eq ""} {
                error "Config lookup by name requires project context"
            }
            set project_id [project_get_id $project]
            set where_clause "c.name = :name_or_id AND c.project_id = :project_id"
        }
        
        set result ""
        configdb eval "
            SELECT c.id, c.project_id, p.name as project_name,
                   c.name, c.description, c.script_source, 
                   c.system, c.protocol, c.variant, c.subject,
                   c.variant_args, c.params, c.file_template,
                   c.tags, c.created_by, c.created_at, c.updated_at,
                   c.last_used_at, c.use_count, c.archived
            FROM configs c
            JOIN projects p ON p.id = c.project_id
            WHERE $where_clause AND c.archived = 0
        " row {
            set result [dict create \
                id            $row(id) \
                project_id    $row(project_id) \
                project_name  $row(project_name) \
                name          $row(name) \
                description   $row(description) \
                script_source $row(script_source) \
                system        $row(system) \
                protocol      $row(protocol) \
                variant       $row(variant) \
                subject       $row(subject) \
                variant_args  [json_to_dict $row(variant_args)] \
                params        [json_to_dict $row(params)] \
                file_template $row(file_template) \
                tags          [json_to_dict $row(tags)] \
                created_by    $row(created_by) \
                created_at    $row(created_at) \
                updated_at    $row(updated_at) \
                last_used_at  $row(last_used_at) \
                use_count     $row(use_count) \
                archived      $row(archived)]
        }
        
        return $result
    }
    
    proc exists {name_or_id args} {
        set config [get $name_or_id {*}$args]
        return [expr {$config ne ""}]
    }
    
    # NOTE: this shadows Tcl's `list` for every proc in ess::configs.
    # Inside this namespace build lists with ::list.
    proc list {args} {
        variable active_project
        
        set project ""
        set tags {}
        set system ""
        set search ""
        set limit 100
        set all 0
        
        foreach {key value} $args {
            switch -- $key {
                -project  { set project $value }
                -tags     { set tags $value }
                -system   { set system $value }
                -search   { set search $value }
                -limit    { set limit $value }
                -all      { set all $value }
            }
        }
        
        set where_clauses {"c.archived = 0"}
        
        # Project filter
        if {!$all} {
            if {$project eq ""} {
                set project $active_project
            }
            if {$project ne ""} {
                set project_id [project_get_id $project]
                lappend where_clauses "c.project_id = :project_id"
            }
        }
        
        if {$system ne ""} {
            lappend where_clauses "c.system = :system"
        }
        
        if {$search ne ""} {
            lappend where_clauses "(c.name LIKE '%' || :search || '%' OR c.description LIKE '%' || :search || '%')"
        }
        
        foreach tag $tags {
            lappend where_clauses "c.tags LIKE '%\"$tag\"%'"
        }
        
        set where_sql "WHERE [join $where_clauses { AND }]"
        
        set results {}
        configdb eval "
            SELECT c.id, c.project_id, p.name as project_name,
                   c.name, c.description, c.system, c.protocol, c.variant,
                   c.subject, c.tags, c.file_template, c.use_count, c.last_used_at
            FROM configs c
            JOIN projects p ON p.id = c.project_id
            $where_sql
            ORDER BY c.use_count DESC, c.last_used_at DESC
            LIMIT :limit
        " row {
            lappend results [dict create \
                id           $row(id) \
                project_id   $row(project_id) \
                project_name $row(project_name) \
                name         $row(name) \
                description  $row(description) \
                system       $row(system) \
                protocol     $row(protocol) \
                variant      $row(variant) \
                subject      $row(subject) \
                tags         [json_to_dict $row(tags)] \
                file_template $row(file_template) \
                use_count    $row(use_count) \
                last_used_at $row(last_used_at)]
        }
        
        return $results
    }
    
    #=========================================================================
    # Config Update/Delete Operations
    #=========================================================================
    
    proc update {name_or_id args} {
        # Extract project option first
        set project ""
        set update_args {}
        foreach {k v} $args {
            if {$k eq "-project"} {
                set project $v
            } else {
                lappend update_args $k $v
            }
        }
        
        set config [get $name_or_id -project $project]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }
        
        set config_id [dict get $config id]
        
        foreach {key value} $update_args {
            switch -- $key {
                -name {
                    configdb eval {
                        UPDATE configs SET name = :value, 
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
                -description {
                    configdb eval {
                        UPDATE configs SET description = :value,
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
                -subject {
                    configdb eval {
                        UPDATE configs SET subject = :value,
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
                -tags {
                    set json [tags_to_json $value]
                    configdb eval {
                        UPDATE configs SET tags = :json,
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
                -file_template {
                    configdb eval {
                        UPDATE configs SET file_template = :value,
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
                -variant_args {
                    set json [dict_to_json $value]
                    configdb eval {
                        UPDATE configs SET variant_args = :json,
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
                -params {
                    set json [dict_to_json $value]
                    configdb eval {
                        UPDATE configs SET params = :json,
                        updated_at = strftime('%s','now') WHERE id = :config_id
                    }
                }
            }
        }
	mark_modified [dict get $config project_name]
        publish_configs
        # renaming the loaded config renames it in the status bar too
        variable current_id
        if {$current_id eq $config_id && [dict exists $update_args -name]} {
            dservSet configs/current [dict_to_json [dict create \
                id      $config_id \
                name    [dict get $update_args -name] \
                project [dict get $config project_name]]]
        }
        # an Edit of the loaded config moves the mark it is measured against
        publish_current_modified
        return $config_id
    }
    
    proc archive {name_or_id args} {
        set project ""
        foreach {k v} $args {
            if {$k eq "-project"} { set project $v }
        }
        
        set config [get $name_or_id -project $project]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }
        
        set config_id [dict get $config id]
        
        # Check if in any queue
        set in_queues [configdb onecolumn {
            SELECT COUNT(*) FROM queue_items WHERE config_id = :config_id
        }]
        if {$in_queues > 0} {
            error "Cannot archive config that is in $in_queues queue(s)"
        }

	set old_name [dict get $config name]
        set archived_name "${old_name}_archived_[clock seconds]"
        
        configdb eval {
            UPDATE configs SET archived = 1, name = :archived_name,
            updated_at = strftime('%s','now') WHERE id = :config_id
        }	
        
        log info "Archived config: [dict get $config name]"
	mark_modified [dict get $config project_name]
        publish_configs
        return $config_id
    }
    
    proc delete {name_or_id args} {
        set project ""
        foreach {k v} $args {
            if {$k eq "-project"} { set project $v }
        }
        
        set config [get $name_or_id -project $project]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }
        
        set config_id [dict get $config id]
        
        # Check if in any queue
        set in_queues [configdb onecolumn {
            SELECT COUNT(*) FROM queue_items WHERE config_id = :config_id
        }]
        if {$in_queues > 0} {
            error "Cannot delete config that is in $in_queues queue(s)"
        }
        
        configdb eval {DELETE FROM configs WHERE id = :config_id}
        
        log info "Deleted config: [dict get $config name]"
	mark_modified [dict get $config project_name]
        publish_configs
        return $config_id
    }
    
    proc clone {name_or_id new_name args} {
        set project ""
        set to_project ""
        set overrides {}
        
        foreach {k v} $args {
            switch -- $k {
                -project { set project $v }
                -to_project { set to_project $v }
                default { lappend overrides $k $v }
            }
        }
        
        set config [get $name_or_id -project $project]
        if {$config eq ""} {
            error "Config not found: $name_or_id"
        }
        
        # Target project
        if {$to_project eq ""} {
            set to_project [dict get $config project_name]
        }
        
        # Start with source values
        set new_config $config
        dict set new_config name $new_name
        dict unset new_config id
        dict unset new_config project_id
        dict unset new_config project_name
        dict unset new_config created_at
        dict unset new_config updated_at
        dict unset new_config last_used_at
        dict unset new_config use_count
        dict unset new_config archived
        
        # Apply overrides
        foreach {k v} $overrides {
            set field [string range $k 1 end]  ;# Remove leading -
            if {$field in {description subject tags file_template variant_args params}} {
                dict set new_config $field $v
            }
        }
        
        # Create
        set new_id [create $to_project $new_name \
            [dict get $new_config system] \
            [dict get $new_config protocol] \
            [dict get $new_config variant] \
            -description [dict get $new_config description] \
            -script_source [dict get $new_config script_source] \
            -subject [dict get $new_config subject] \
            -variant_args [dict get $new_config variant_args] \
            -params [dict get $new_config params] \
            -tags [dict get $new_config tags] \
            -file_template [dict get $new_config file_template]]
        
	mark_modified $to_project
        log info "Cloned config [dict get $config name] -> $new_name"
        return $new_id
    }
    
    #=========================================================================
    # Publishing for Reactive UIs
    #=========================================================================
    
    proc publish_projects {} {
        set obj [yajl create #auto]
        $obj array_open
        
        foreach proj [project_list] {
            $obj map_open
            $obj string "id" number [dict get $proj id]
            $obj string "name" string [dict get $proj name]
            $obj string "description" string [dict get $proj description]
            $obj string "config_count" number [dict get $proj config_count]
            $obj string "queue_count" number [dict get $proj queue_count]
            $obj map_close
        }
        
        $obj array_close
        set result [$obj get]
        $obj delete
        
        dservSet projects/list $result
    }
    
    proc publish_configs {} {
        variable active_project
        
        set obj [yajl create #auto]
        $obj array_open
        
        # configs/list is the ACTIVE project's view. With no active project
        # publish an empty list -- never the cross-project union, which a
        # GUI holding a stale projects/active renders as an ever-growing
        # pile of every synced project's configs.
        set configs {}
        if {$active_project ne ""} {
            set configs [::ess::configs::list -project $active_project -limit 100]
        }
        
        foreach cfg $configs {
            $obj map_open
            $obj string "id" number [dict get $cfg id]
            $obj string "name" string [dict get $cfg name]
            $obj string "project" string [dict get $cfg project_name]
            $obj string "description" string [dict get $cfg description]
            $obj string "system" string [dict get $cfg system]
            $obj string "protocol" string [dict get $cfg protocol]
            $obj string "variant" string [dict get $cfg variant]
            $obj string "subject" string [dict get $cfg subject]
            $obj string "file_template" string [dict get $cfg file_template]
            $obj string "use_count" number [dict get $cfg use_count]
            
            $obj string "tags" array_open
            foreach tag [dict get $cfg tags] {
                $obj string $tag
            }
            $obj array_close
            
            $obj map_close
        }
        
        $obj array_close
        set result [$obj get]
        $obj delete
        
        dservSet configs/list $result
    }
    
    proc publish_queues {} {
        # Delegate to queue module if it exists
        if {[namespace exists ::ess_queues]} {
            ::ess_queues::publish_list
        }
    }
    
    proc publish_all {} {
        publish_projects
        publish_configs
        publish_queues
    }
    
    #=========================================================================
    # Helpers
    #=========================================================================
    
    proc tags_to_json {tags} {
        set obj [yajl create #auto]
        $obj array_open
        foreach tag $tags {
            $obj string $tag
        }
        $obj array_close
        set result [$obj get]
        $obj delete
        return $result
    }
    
    proc get_current_user {} {
        if {[info exists ::env(USER)]} {
            return $::env(USER)
        } elseif {[info exists ::env(ESS_USER)]} {
            return $::env(ESS_USER)
        } else {
            return "unknown"
        }
    }
    
    proc log {level msg} {
        if {[catch {dservSet configs/log "\[$level\] $msg"}]} {
            puts "ess::configs $level: $msg"
        }
    }

}
