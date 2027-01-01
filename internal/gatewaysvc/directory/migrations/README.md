# Directory migrations

The tables of an agent's directory (design/spec/351-agent-directory.md section 14.1): one row per commit that was live, and the packs its repository is restored from. The live version, the last good one and the switch are in `gw_agent_directory`, a table of the projection. They run under the migration service name `gateway.directory`.
