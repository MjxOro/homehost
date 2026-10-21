-- Paper, Fabric and Valheim become installable recipes with their own steps.
ALTER TABLE server_requests DROP CONSTRAINT IF EXISTS server_requests_recipe_id_check;
ALTER TABLE server_requests ADD CONSTRAINT server_requests_recipe_id_check
  CHECK (recipe_id IS NULL OR recipe_id IN ('node','python','docker','code_server','minecraft_java','minecraft_paper','minecraft_fabric','minecraft_bedrock','valheim'));

ALTER TABLE server_requests DROP CONSTRAINT IF EXISTS server_requests_setup_step_check;
ALTER TABLE server_requests ADD CONSTRAINT server_requests_setup_step_check
  CHECK (setup_step IS NULL OR setup_step IN ('update_packages','install_java','download_minecraft','install_paper','install_fabric','configure_minecraft','install_valheim','configure_valheim','start_valheim','wait_valheim','install_node','install_python','install_docker','start_service','wait_ready'));
