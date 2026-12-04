-- NOT VALID skips the table scan: every existing row satisfies the narrower old constraint, and new rows are still checked.
alter table graph_v2_nodes drop constraint graph_v2_nodes_kind_check;
alter table graph_v2_nodes add constraint graph_v2_nodes_kind_check check (kind in ('repository','symbol','file','module','class','struct','interface','trait','protocol','function','method','property','field','variable','constant','enum','enum_member','type_alias','namespace','parameter','import','export','route','component','union','closure','local','type_parameter','builtin','table','column')) not valid;

alter table graph_v2_edges drop constraint graph_v2_edges_kind_check;
alter table graph_v2_edges add constraint graph_v2_edges_kind_check check (kind between 1 and 30) not valid;

alter table graph_v2_unresolved drop constraint graph_v2_unresolved_kind_check;
alter table graph_v2_unresolved add constraint graph_v2_unresolved_kind_check check (kind in ('contains','imports','references','calls','extends','implements','exports','type_of','returns','instantiates','overrides','decorates','navigates','reads','writes','captures','throws','spawns','sends','receives','tests','composes','aliases','renders','queries','reads_column','writes_column','arg_of','returns_to','value_flow','function_ref')) not valid;
