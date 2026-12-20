"""Read-only isolation inventory and independent phase validation; NEVER executes a cutover.

All remote SQL is read-only. No Docker control, host file creation, Redis write,
authentication refresh or provider request is available through this helper.
Private manifests use the existing CurrentUser-DPAPI adapter, separately from
the shared acceptance state. See FEISHU_ISOLATION_EXECUTION.md before use.
"""

import argparse
import ast
import datetime
import hashlib
import inspect
import json
from pathlib import Path
import re
import subprocess
import uuid


PG = 'knowhub-feishu-v2-d6e99d894d3a-postgres-1'
REDIS = 'knowhub-feishu-single-redis-20261211'
OLD_DB = 'feishu_reliability_main_retry1_20261211'
TENANT = 10031
SETTING_KEYS = ['integration.feishu.personal_app'] + [
    'model.default.' + role + '_id' for role in ['chat', 'summary', 'embedding', 'rerank', 'vlm', 'asr']
]
TENANT_COLUMNS = ('id,name,description,status,retriever_engines,business,storage_quota,'
                  'default_settings,created_at,deleted_at')
USER_COLUMNS = ('id,username,email,password_hash,tenant_id,is_active,can_access_all_tenants,'
                'is_system_admin,created_at,updated_at,deleted_at')
SETTING_COLUMNS = ('key,value,value_type,category,description,is_secret,requires_restart,'
                   'last_modified_by,created_at,updated_at')
MODEL_COLUMNS = ('id,tenant_id,name,display_name,type,source,description,parameters,is_default,'
                 'is_builtin,managed_by,status,deleted_at')
EMPTY_TABLES = ['knowledge_bases', 'knowledges', 'chunks', 'resources', 'resource_bindings',
                'data_sources', 'sync_logs', 'task_pending_ops',
                'feishu_connections', 'feishu_oauth_states', 'feishu_personal_imports',
                'feishu_personal_attempts', 'feishu_legacy_resources', 'tenant_api_keys',
                'feishu_personal_resources', 'feishu_personal_grant_epochs', 'feishu_legacy_attempts',
                'vector_stores', 'task_dead_letters', 'knowledge_asset_lifecycles', 'knowledge_asset_wiki_holds']
PHASES = ['authorize-app2-start', 'verify-authorized-app2', 'attest-mount-repair', 'inspect', 'reinspect-prepared', 'validate-prepare', 'validate-cutover', 'verify']
SEED_ROWS = {
    'model_catalog_configs': {'id': 1, 'version': 0, 'overlay': {'providers': {}}, 'history': [], 'updated_by': ''},
    'source_id_link_policy_state': {'id': 1, 'enabled': True},
    'evaluation_run_admission': {'id': 1, 'revision': 0},
}
ENDPOINT_KEYS = ['REDIS_ADDR', 'REDIS_URL', 'REDIS_DB', 'DB_HOST', 'DB_PORT', 'DB_NAME',
                 'PGHOST', 'PGPORT', 'PGDATABASE', 'DATABASE_URL', 'POSTGRES_DSN', 'PGVECTOR_DSN', 'DB_DSN', 'PG_DSN']
READINESS_ORIGIN = 'http://172.30.232.42:8080'


# These are complete-definition byte hashes, not SQL canonicalization rules.
# Source chain000000..003072; audited18 CRLF functions /33 enum CHECK forms /
# 000002 embeddings BM25 JSON formatting only. Every unlisted byte difference fails.
SOURCE_CHAIN_LF_SHA256 = '8f46054daae9d6152f9a415a0b4280ddae80e704ee72a8d724031e800e5e9020'
ATTESTED_SCHEMA_FORMS = {
    'functions': {
        'CREATE OR REPLACE FUNCTION public.chunk_images_sync()': (
            '9490e93a8558b0716338a4ddf4efaf790d7c0ff868347d6cbb7463f636cd5d6b',
            '1b1fb59cecd088eeedc8f487b268292a7f8505f9c4b24c57e13578fe63ef2e6f'),
        'CREATE OR REPLACE FUNCTION public.chunk_images_try_jsonb(raw text)': (
            'cd4d55fee9514fc7fb60c98e2770ae6210a79a8648265035ebcacb3cfe4ff638',
            '2e23001ce5fe7b8ceae4959f1d1d96abf07fed8e09d00bd5b04fce99a7aeead9'),
        'CREATE OR REPLACE FUNCTION public.feishu_enforce_current_attempt_principal()': (
            'beef679720b74dce80890fdf41a87f68bee9e902aff3794d4b37db35bba7742d',
            '2c595ffd6c9d74e650a4b25b4075ba8ad1afcdde356e5664a222b3c42b2e5d00'),
        'CREATE OR REPLACE FUNCTION public.feishu_record_import_principal()': (
            '2e1571a8713e2f10c357a47dae6ff5e4836be18e2109c0a73a68021634485fb4',
            '2df32683ebe65273a229101b4137800a226140c6654b258590b53f325087e1fc'),
        'CREATE OR REPLACE FUNCTION public.knowhub_content_digest(k knowledges)': (
            'e9947b7909af47eff031cc9324e654ebef52be3ed0362bf6c7e63980621e39c6',
            'be7e6553d6d0e123e672b5627ed9afe31ee24c899746d668b06430c7d55ab70a'),
        'CREATE OR REPLACE FUNCTION public.knowhub_document_epoch()': (
            'ebffdf9c28e1593362ef05cebc6a99ab2a714e7a690988a883ca3d334e7ce6f8',
            '4ca6714f85ba58c26346fa01544c5a0d9ae2265f1c3d84c33331077c07b717d6'),
        'CREATE OR REPLACE FUNCTION public.knowhub_document_epoch_truncate()': (
            'ce6ad7f7e1216b3714b72be4f35ae148a31fc276f83616ee147ce7514e312f0d',
            'ea2b0b09203604eaa4eb374b1e49015d8533ad0848a20d33279f12fb91d1ba80'),
        'CREATE OR REPLACE FUNCTION public.knowhub_faq_content_change()': (
            'ad6ce33f63f815be7012201f595a4eabdd2517049d07e27e80d7bec1a39876ae',
            '1a65c3e179b529b56e4a693c6b8db3bd4d221ca972045ffe16bf3fbfd555de41'),
        'CREATE OR REPLACE FUNCTION public.knowhub_faq_digest(c chunks)': (
            '613f3925678eb9653ad4136c4c7633f87acea042bb0a81ba597fa59108e543a5',
            'e7e38489c2d2208f74e38d7f9d9665cf3c11b68cd9b5016dad29a29da1232716'),
        'CREATE OR REPLACE FUNCTION public.knowhub_feishu_legacy_write_fence()': (
            'e3e1f8d458f5cc20b73c45c11e251a0f7a8ca2e1681d4ee88b73397f1ac362c8',
            '6d8875a16b644ae535ccdb936543fff5c9b99150e175d37f1f431f8d270299a4'),
        'CREATE OR REPLACE FUNCTION public.knowhub_knowledge_content_change()': (
            '66502dad812bf8d7fe04b78da427906b0dbef09980777bec38beea9343593cab',
            'dd968a8ab4c58aa8884a259ef7ffadde8679eca8e98922daaaf5978523d935dd'),
        'CREATE OR REPLACE FUNCTION public.knowhub_personal_content_change()': (
            '1c0a372cd5ea23ffffc5030fe6d409ab7f8814b13bfd31edcf5ecb9056928ba7',
            'd9c9e6498e6caa1d3c3eb88ab18b77fae020aa570800e3814a8c3a8f51b6e1d4'),
        'CREATE OR REPLACE FUNCTION public.knowhub_record_content_change(entry text, kb character varying, d text, gone boolean)': (
            'e733b363350826b8f9f56921565f6bfa288c94fb67af0fb977ee169202125e69',
            'fbd493087fbf744803a99bdbe7d35325387145cbe95cf114269cf522eb8ffe00'),
        'CREATE OR REPLACE FUNCTION public.unify_prompt_placeholder(input text)': (
            '2a90a6ad354d66411f23c44d7270b98b869c96fb28df88bab241b7c4da44a284',
            '6d73c1e1ad4a91e7d6956348970004fb1f2cc40ef4b644c3d44ab564d3866c54'),
        'CREATE OR REPLACE FUNCTION public.update_mcp_services_updated_at()': (
            '54ea01faa283703ab90115bb7b1c771d35e248c269156b36d9aee1432f6c5e89',
            'f54890aaef966b1cd3e7d9180bf7c5581687beec2441a79c67da79de42a1691d'),
        'CREATE OR REPLACE FUNCTION public.validate_api_key_kb_scope()': (
            '59151019f1cfe0f4642e60b5fe98c9f7097d2d34590276c1be39641c8c60d534',
            '3402a9303eeccb11152d4e5a421e77812f75feba3a151569b7c9597c17f3551e'),
        'CREATE OR REPLACE FUNCTION public.validate_api_key_tenant_scope()': (
            'a87a355a3a12173fff7fac1497c3e8be97cab4e95ac0bbe3391f132f2742035b',
            '960c99a714b91b78c1482abbf418044ab2c0d480e90194315b17b146efc31ef4'),
        'CREATE OR REPLACE FUNCTION public.wiki_mcp_invalidate()': (
            '3fe93b8068879a7142222fc1aee1ae9039a2bac5fdcb17c55353805ccb6259ee',
            'ba4b9c45107cf3bd541e246a1ac1955c81c666e08534c63ac2e3a85ca7788677'),
    },
    'constraints': {
        ('api_key_kb_scopes', 'api_key_kb_scopes_source_type_check'): (
            '8126c383bb43ebba5797d6718ed3858b46d1750aacdc914e5b8d2b61848349a9',
            'e19bc73f74eaf768ea1dcff70a7cc9701ffb5aeb3c29cae84c7727a27298d590'),
        ('api_key_tenant_scopes', 'api_key_tenant_scopes_kb_scope_mode_check'): (
            '26bb3219f84d1d19a4a44e17ef74fa50b1b14000cc08c90ae35e3ca8ad988820',
            'b56d37fd5d141434aa2eae00c03934512f51e4ed69826934ed1c19e39c474abb'),
        ('document_subject_grants', 'document_subject_grants_operation_check'): (
            '1daff3206b99ac11f5c1724743293fcb4a499de6021c2e868fb687cb58319aeb',
            '1904b1a021518bbecabf0a4539996ab5859ad5fa89486a32e853876ef919657f'),
        ('document_subject_grants', 'document_subject_grants_state_check'): (
            '6984d339e1800d441c73206b50deb01cde1676e4e5e8411ee9914c83398e6802',
            '412fde3071a6f4b89c28f8b4aa9615bea0c4430bb5a775b7c714b712a9a848e5'),
        ('enterprise_space_policies', 'enterprise_space_policies_content_class_check'): (
            'd0b03535c442fac5a08f4c4ef092765c6d00a5745db54f25628e88891c94cb01',
            '084fc7d1fb3364db74ec10052e2a779fb5517bf004c6305f26e5dbfca8b4ef8b'),
        ('enterprise_space_policies', 'enterprise_space_policies_policy_check'): (
            '2333be83b6a70f2db4659870883b692de046de65366a4e58229c1e30955d2e3a',
            '749037bb7f460c7f9510abb5c96ff993dec2e10ce83ddd11034e532573a43071'),
        ('enterprise_space_policies', 'enterprise_space_policies_source_acl_state_check'): (
            '4aafbf5d49a14faf3bddca60d49915f3d2c7f8fe3aeebc122ecce092a2fd2f2d',
            'a2fc97791b80e94807bf3a0d52519e6caaaaf736ba0dc7ea9fb67db3d63b421c'),
        ('enterprise_space_policies', 'enterprise_space_policies_state_check'): (
            '972478c27e3f84a9584cb4844c965f8e618473a363ec796aaaf0913c565c4c61',
            '257e1a3964cc7906c7ba934c57044dfbd7baff7c501b53b1a861f13213f9b602'),
        ('feishu_collections', 'feishu_collections_auth_mode_check'): (
            '971c1b647f5ac973a22245815ac77cec2ae0480b2bd038d02bb227f2d942f4f3',
            'd249ebc603ce15f4cee1b254fc7b2bc7e17711e8e0acc52e164edc857a69fe98'),
        ('feishu_collections', 'feishu_collections_kind_check'): (
            '12bf8807f754bcd68d07cce6d92737b8578e89d49450f3ea404cdd99b0db6030',
            '7440b66c3b8c200256e4c8561ce6d6e48341dde34041cb9dca07c563c4cfd72d'),
        ('feishu_collections', 'feishu_collections_state_check'): (
            '3b27c76825ad1ceb658ab657b9d1344a66059ead9e11176bd314156e3f770b65',
            '7130b79983f853db7800cb13128973af224801dd098c8ac589bf022e71a5ae5a'),
        ('feishu_import_batches', 'feishu_import_batches_auth_mode_check'): (
            '971c1b647f5ac973a22245815ac77cec2ae0480b2bd038d02bb227f2d942f4f3',
            'd249ebc603ce15f4cee1b254fc7b2bc7e17711e8e0acc52e164edc857a69fe98'),
        ('feishu_import_principal_history', 'feishu_import_principal_history_auth_mode_check'): (
            '971c1b647f5ac973a22245815ac77cec2ae0480b2bd038d02bb227f2d942f4f3',
            'd249ebc603ce15f4cee1b254fc7b2bc7e17711e8e0acc52e164edc857a69fe98'),
        ('feishu_permission_collaboration', 'feishu_permission_collaboration_action_check'): (
            '8a95299a6c6cf8ed6bc9d64e2c2c5fd301e96f2eb6d6b1d058c1c1d8966cd85e',
            '6444ab61e7ac0148c37724647156f006c071c2a19522ae031298d76a3d1e2ecc'),
        ('feishu_sharing_approvals', 'feishu_sharing_approvals_state_check'): (
            '6984d339e1800d441c73206b50deb01cde1676e4e5e8411ee9914c83398e6802',
            '412fde3071a6f4b89c28f8b4aa9615bea0c4430bb5a775b7c714b712a9a848e5'),
        ('im_channels', 'chk_im_channels_session_mode'): (
            '403f319cb0ce2645ff310a527010ba05f110303cfbf513ade2f9b0253653d67f',
            '0d837e19b5898ef031c46aeab661aeadbb2acc181803689ce41385698475b9ec'),
        ('kb_publication_policies', 'kb_publication_policies_content_class_check'): (
            'd0b03535c442fac5a08f4c4ef092765c6d00a5745db54f25628e88891c94cb01',
            '084fc7d1fb3364db74ec10052e2a779fb5517bf004c6305f26e5dbfca8b4ef8b'),
        ('kb_publication_policies', 'kb_publication_policies_policy_check'): (
            '2333be83b6a70f2db4659870883b692de046de65366a4e58229c1e30955d2e3a',
            '749037bb7f460c7f9510abb5c96ff993dec2e10ce83ddd11034e532573a43071'),
        ('kb_publication_policies', 'kb_publication_policies_source_acl_state_check'): (
            '4aafbf5d49a14faf3bddca60d49915f3d2c7f8fe3aeebc122ecce092a2fd2f2d',
            'a2fc97791b80e94807bf3a0d52519e6caaaaf736ba0dc7ea9fb67db3d63b421c'),
        ('kb_publication_policies', 'kb_publication_policies_state_check'): (
            '972478c27e3f84a9584cb4844c965f8e618473a363ec796aaaf0913c565c4c61',
            '257e1a3964cc7906c7ba934c57044dfbd7baff7c501b53b1a861f13213f9b602'),
        ('knowledge_access_policies', 'knowledge_access_policies_content_class_check'): (
            'd0b03535c442fac5a08f4c4ef092765c6d00a5745db54f25628e88891c94cb01',
            '084fc7d1fb3364db74ec10052e2a779fb5517bf004c6305f26e5dbfca8b4ef8b'),
        ('knowledge_access_policies', 'knowledge_access_policies_policy_check'): (
            '2333be83b6a70f2db4659870883b692de046de65366a4e58229c1e30955d2e3a',
            '749037bb7f460c7f9510abb5c96ff993dec2e10ce83ddd11034e532573a43071'),
        ('knowledge_access_policies', 'knowledge_access_policies_source_acl_state_check'): (
            '4aafbf5d49a14faf3bddca60d49915f3d2c7f8fe3aeebc122ecce092a2fd2f2d',
            'a2fc97791b80e94807bf3a0d52519e6caaaaf736ba0dc7ea9fb67db3d63b421c'),
        ('knowledge_access_policies', 'knowledge_access_policies_state_check'): (
            '972478c27e3f84a9584cb4844c965f8e618473a363ec796aaaf0913c565c4c61',
            '257e1a3964cc7906c7ba934c57044dfbd7baff7c501b53b1a861f13213f9b602'),
        ('mcp_usage_events', 'mcp_usage_events_direction_check'): (
            'f99ba9402d8ba24e434fb235a1b4541c15e3d382e2cbff03a853f0bf243bf7c1',
            '841aef93408b0b4d671bfbd8fb0a6a68d4822d55bfac786f6f4dbd12557e46a3'),
        ('model_usage_events', 'model_usage_events_usage_source_check'): (
            '2ce8425cf9a6ad064d915bbd4dcd111bdb587305741cc233c1bb8a1d5b5fac0a',
            '2c17f7e051cc8a936f232b875414f1fe2731d04c763702fa2b0965e7efab1a2f'),
        ('tenant_access_requests', 'tenant_access_requests_status_check'): (
            '2e842237d6d8b112a226637a2afe6d1d9ed8c2063691ce45dbb7f966632f5e5e',
            'f211fd2ef6681b9331f208866888a7f4f4d03cf28201ce8dee0c684512d8de13'),
        ('tenant_api_keys', 'tenant_api_keys_personal_scope_mode_check'): (
            '02c7be6359de348ab1bbe0b9326282948c7ff31cc1d9ffda27f7e32d9cb2ab5b',
            'dd53e0c34bae0cc6ed2d84f6259b6597003e26357398310e5eb97745e52dd94e'),
        ('tenant_portal_configs', 'tenant_portal_configs_category_check'): (
            'a09871ecceecb38da8d6e089a010c897f4fe89320e401c9ac5ce8df6bdf74d88',
            'eb1daa7697d16f46fdc7099d67151082f5dbd6c376443b90787a78661ee5a3ab'),
        ('tenant_portal_configs', 'tenant_portal_configs_status_check'): (
            '46a8ec19512e56dcea6bb186935071aac08f4871f2f003874d04052050fe10c0',
            '7123d0eaeacd483e9ddddfa8f77906d7a978b844d95808b4ddd582b0c593b6ae'),
        ('usage_resource_links', 'usage_resource_links_event_kind_check'): (
            '27d25c2dfe07263dd3f2f01740bc40fe9195e4cdb685f89967db001f5ff8950c',
            '3e38ae8ab3e1ad1d6b27a9a005d1a627db2c27549bdf6c8e15ccc32445a1489c'),
        ('usage_resource_links', 'usage_resource_links_resource_type_check'): (
            '8ee54807de5f32e04b6c4d10ffcf83e6bdbcf60d69a1e06d87d283438a5c24ff',
            '2d1be50fa15fc32b31dafa560a466ddd588cc08158e309d83694a54ddcc2253e'),
        ('wiki_generation_checkpoints', 'wiki_generation_checkpoints_state_check'): (
            '6219bdcc3a6baa081b29055bf6e013e66849d2cfdb6603e548b0565633d83f97',
            'ed37934a9ae3d9dc52a0c9d160b2b521c7745d3271243211a2326fed618534fc'),
    },
    'indexes': {
        ('embeddings', 'embeddings_search_idx'): (
            '37a980432594a9442d300b0d887dfe2b50fb96aaba5cbfc964ab76fdd406c513',
            'da5a7677ab8c5d079c2c1d8e3c6d79ae9f08b8d6edeb0422ac2311a592b8b8d6'),
    },
}


VENDOR_EXTENSIONS = {'fuzzystrmatch': '1.2',
 'pg_ivm': '1.13',
 'pg_stat_statements': '1.11',
 'postgis': '3.6.2',
 'postgis_tiger_geocoder': '3.6.2',
 'postgis_topology': '3.6.2'}
VENDOR_RELATIONS = [{'extension': 'pg_ivm', 'schema': 'pgivm', 'name': 'pg_ivm_immv', 'kind': 'r'},
 {'extension': 'postgis', 'schema': 'public', 'name': 'spatial_ref_sys', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'addr', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'addrfeat', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'bg', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'county', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'county_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'countysub_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'cousub', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'direction_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'edges', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'faces', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'featnames', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'geocode_settings', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder',
  'schema': 'tiger',
  'name': 'geocode_settings_default',
  'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'loader_lookuptables', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'loader_platform', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'loader_variables', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'pagc_gaz', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'pagc_lex', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'pagc_rules', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'place', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'place_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'secondary_unit_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'state', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'state_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'street_type_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'tabblock', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'tabblock20', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'tract', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'zcta5', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'zip_lookup', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'zip_lookup_all', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'zip_lookup_base', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'zip_state', 'kind': 'r'},
 {'extension': 'postgis_tiger_geocoder', 'schema': 'tiger', 'name': 'zip_state_loc', 'kind': 'r'},
 {'extension': 'postgis_topology', 'schema': 'topology', 'name': 'layer', 'kind': 'r'},
 {'extension': 'postgis_topology', 'schema': 'topology', 'name': 'topology', 'kind': 'r'}]
VENDOR_ARTIFACTS = [{'path': '/usr/share/postgresql/17/extension/fuzzystrmatch--1.1--1.2.sql',
  'size': 351,
  'sha256': '69c66f21261fb48cf64bbcfccc204a5f5bb078d0d3dbd1bdbb3f2fc7fd99ea31'},
 {'path': '/usr/share/postgresql/17/extension/fuzzystrmatch--1.1.sql',
  'size': 1576,
  'sha256': '84009c54e3756973a0e8c5786161eb5bbd1d45b83d2f1c717ecac2917ae6cf06'},
 {'path': '/usr/share/postgresql/17/extension/fuzzystrmatch.control',
  'size': 190,
  'sha256': '03cb75eb2e7602c93bae23f6912a9cb6728229c1118434505ff26958829045d4'},
 {'path': '/usr/share/postgresql/17/extension/pg_ivm--1.10--1.11.sql',
  'size': 0,
  'sha256': 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'},
 {'path': '/usr/share/postgresql/17/extension/pg_ivm--1.10.sql',
  'size': 1317,
  'sha256': '37d0dc1d878f7f0ac2ba13826c0a7dc1a4c0892cd72776767f838bd842d0c02c'},
 {'path': '/usr/share/postgresql/17/extension/pg_ivm--1.11--1.12.sql',
  'size': 0,
  'sha256': 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'},
 {'path': '/usr/share/postgresql/17/extension/pg_ivm--1.12--1.13.sql',
  'size': 0,
  'sha256': 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'},
 {'path': '/usr/share/postgresql/17/extension/pg_ivm.control',
  'size': 212,
  'sha256': 'e519e78d812bf6b30e450b8261f6d7a319cfd268c432b71e3b9e7f9113b091b6'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.10--1.11.sql',
  'size': 2644,
  'sha256': '91165d66ca91a64c6fee227e601641cc35771ddebc6213f9162eefaffdc5b0aa'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.4--1.5.sql',
  'size': 305,
  'sha256': '2f0256a0f057d6bbf62fec58045f06e31974d8d391f553b6ba48fb8583962b86'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.4.sql',
  'size': 1427,
  'sha256': '2bf423c3cebe2fcce8ac589f4b12cbdd6c4e678520d5d8bd76bbf21d7d86a185'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.5--1.6.sql',
  'size': 376,
  'sha256': '7c537b11d4bb551208b8f61ecc240ab8af9ba779b76fbd653bd12f38bfe28dc6'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.6--1.7.sql',
  'size': 806,
  'sha256': '7a5ffffffbff4eab6dff365f8cdb63fd5b675674e2ab52a53adf705aec45fc73'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.7--1.8.sql',
  'size': 1744,
  'sha256': '049ebb696bfbd46fe5b9695a3b44aa6f4059e360e1edd2c047f9c0a0d5f619dd'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.8--1.9.sql',
  'size': 2128,
  'sha256': '56b838f8d2eb7dcad313370d656fc6a8d886574e93ddc1d942c6d9af85b89d57'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements--1.9--1.10.sql',
  'size': 2114,
  'sha256': 'cfb235d790cceb4bb64dc1e23211114324a978b6ea874fe143bf6acc64bc6171'},
 {'path': '/usr/share/postgresql/17/extension/pg_stat_statements.control',
  'size': 205,
  'sha256': 'def533a679b8033cffb2e07949c8f65b13805c3a13de2d4b3218a6404eee51c9'},
 {'path': '/usr/share/postgresql/17/extension/postgis--3.6.2.sql',
  'size': 7478096,
  'sha256': '75c0e6e535172a4c3b270a58c5a6854c4403a979168f9ba42cb93eb222a34d83'},
 {'path': '/usr/share/postgresql/17/extension/postgis.control',
  'size': 175,
  'sha256': '2802c2bb571cf648daafb834a452a7dc884ef359116a1b17ab4c4acd6155e699'},
 {'path': '/usr/share/postgresql/17/extension/postgis_tiger_geocoder--3.6.2.sql',
  'size': 1071027,
  'sha256': 'b5b0d2a149e8c76dba2088f46542632dd520ada200e392368ca21e6f4d6c80ad'},
 {'path': '/usr/share/postgresql/17/extension/postgis_tiger_geocoder.control',
  'size': 242,
  'sha256': '06de017001724d948e8fcd786bcfb7b557e2015d64b5c35964f52bf3aa108455'},
 {'path': '/usr/share/postgresql/17/extension/postgis_topology--3.6.2.sql',
  'size': 257451,
  'sha256': 'b25dec795e33f0963c71fa5ebf0211cd7b6315dfc2ab1af2b9b7d882889342d0'},
 {'path': '/usr/share/postgresql/17/extension/postgis_topology.control',
  'size': 169,
  'sha256': '20b2dbe09b5ae8fa3eb5130173c6e4af5873f1de464ab84d5aca4babef6e6c86'}]


class Blocked(Exception):
    """A safe public error code; never contains server stderr or raw records."""


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'),
                                     ensure_ascii=False).encode()).hexdigest()


def verify_schema_forms(expected, actual):
    """Only the two fully attested definitions per exact identity are equivalent.

    Hashing the complete definition avoids accepting any new SQL token, quoted
    literal, comment, cast or whitespace variation through a general parser.
    Duplicate identities and unlisted schema categories are rejected as well.
    """
    if set(expected) != set(actual):
        raise Blocked('SCHEMA_CATEGORY_MISMATCH')
    for category in expected:
        if category not in ATTESTED_SCHEMA_FORMS:
            if expected[category] != actual[category]:
                raise Blocked('EXACT_SCHEMA_METADATA_MISMATCH')
            continue
        def keyed(rows):
            result = {}
            if not isinstance(rows, list) or len(rows) > 4096:
                raise Blocked('SCHEMA_DEFINITION_BOUND')
            for row in rows:
                if category == 'functions':
                    if not isinstance(row, str) or not row.startswith('CREATE OR REPLACE FUNCTION public.'):
                        # Procedures and other unlisted definitions still compare
                        # exactly; use their complete first line as identity.
                        if not isinstance(row, str) or not row:
                            raise Blocked('INVALID_SCHEMA_DEFINITION')
                    identity, definition = row.splitlines()[0], row
                else:
                    if not isinstance(row, list) or len(row) != 3 or not all(isinstance(v, str) for v in row):
                        raise Blocked('INVALID_SCHEMA_DEFINITION')
                    identity, definition = tuple(row[:2]), row[2]
                if identity in result or len(definition.encode()) > 262144:
                    raise Blocked('DUPLICATE_OR_OVERSIZED_SCHEMA_DEFINITION')
                result[identity] = definition
            return result
        left, right = keyed(expected[category]), keyed(actual[category])
        if set(left) != set(right):
            raise Blocked('SCHEMA_OBJECT_IDENTITY_MISMATCH')
        for identity, definition in left.items():
            if definition == right[identity]:
                continue
            approved = ATTESTED_SCHEMA_FORMS[category].get(identity)
            hashes = [hashlib.sha256(value.encode()).hexdigest() for value in [definition, right[identity]]]
            if not approved or set(hashes) != set(approved):
                raise Blocked('UNATTESTED_SCHEMA_DEFINITION_DIFFERENCE')


def vendor_snapshot(sql, name):
    """Read only six extension catalogs and their exact attested base relations.

    Complete vendor rows stay inside PostgreSQL; only counts and SHA256 leave.
    The same canonical framing is independently used by root's pristine reference.
    """
    import json

    names = ','.join("'" + key + "'" for key in VENDOR_EXTENSIONS)
    extensions = sql(name, "SELECT COALESCE(jsonb_agg(jsonb_build_object('name',e.extname,"
        "'version',e.extversion,'namespace',n.nspname,'relocatable',e.extrelocatable,"
        "'config',CASE WHEN e.extconfig IS NULL THEN NULL ELSE (SELECT jsonb_agg("
        "cn.nspname||'.'||c.relname ORDER BY u.ord) FROM unnest(e.extconfig) WITH ORDINALITY u(oid,ord) "
        "JOIN pg_class c ON c.oid=u.oid JOIN pg_namespace cn ON cn.oid=c.relnamespace) END,"
        "'condition',to_jsonb(e.extcondition)) ORDER BY e.extname),'[]'::jsonb) "
        "FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname IN (" + names + ')')
    relations = sql(name, "SELECT COALESCE(jsonb_agg(jsonb_build_object('extension',e.extname,"
        "'schema',n.nspname,'name',c.relname,'kind',c.relkind,'columns',(SELECT jsonb_agg("
        "jsonb_build_array(a.attnum,a.attname,tn.nspname,t.typname,a.atttypmod,a.attnotnull,"
        "pg_get_expr(ad.adbin,ad.adrelid),a.attidentity,a.attgenerated) ORDER BY a.attnum) "
        "FROM pg_attribute a JOIN pg_type t ON t.oid=a.atttypid JOIN pg_namespace tn ON tn.oid=t.typnamespace "
        "LEFT JOIN pg_attrdef ad ON ad.adrelid=a.attrelid AND ad.adnum=a.attnum "
        "WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped)) "
        "ORDER BY n.nspname,c.relname),'[]'::jsonb) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace "
        "JOIN pg_depend d ON d.classid='pg_class'::regclass AND d.objid=c.oid "
        "AND d.refclassid='pg_extension'::regclass AND d.deptype='e' "
        "JOIN pg_extension e ON e.oid=d.refobjid WHERE c.relkind IN ('r','p') AND e.extname IN (" + names + ')')
    expected = {(r['schema'], r['name']): r for r in VENDOR_RELATIONS}
    seen, total_bytes = set(), 0
    for relation in relations:
        key = (relation['schema'], relation['name'])
        if key in seen or key not in expected or any(relation[k] != expected[key][k]
                                                   for k in ['extension', 'kind']):
            raise Blocked('UNATTESTED_VENDOR_RELATION_IDENTITY')
        seen.add(key)
        # Names originate only from the finite catalog identity set above.
        table = '"' + key[0] + '"."' + key[1] + '"'
        size = sql(name, "SELECT jsonb_build_object('count',count(*),'bytes',COALESCE(sum("
                   "octet_length(convert_to(to_jsonb(r)::text,'UTF8'))),0)) FROM " + table + ' r')
        if size['count'] > 100000 or size['bytes'] > 16 * 1024**2:
            raise Blocked('VENDOR_ROW_INVENTORY_BOUND')
        total_bytes += size['bytes']
        if total_bytes > 32 * 1024**2:
            raise Blocked('VENDOR_AGGREGATE_INVENTORY_BOUND')
        result = sql(name, "SELECT jsonb_build_object('count',count(*),'rows_sha256',"
            "encode(sha256(convert_to(COALESCE(string_agg(octet_length(convert_to(rowtext,'UTF8'))::text"
            "||':'||rowtext,'' ORDER BY rowtext COLLATE \"C\"),''),'UTF8')),'hex')) "
            "FROM (SELECT to_jsonb(r)::text AS rowtext FROM " + table + ' r) framed')
        if result['count'] != size['count']:
            raise Blocked('VENDOR_ROWS_CHANGED_DURING_OBSERVATION')
        relation.update(result)
    return {'extensions': extensions, 'relations': relations}


def validate_vendor_proof(proof, live):
    """A reviewed independent reference is required; target cannot certify itself."""
    if not isinstance(proof, dict) or proof.get('protocol') != 'knowhub-vendor-reference/v1' or \
            proof.get('row_rule') != 'utf8-length-colon-jsonb-C/v1' or proof.get('status') != 'PASS':
        raise Blocked('INDEPENDENT_VENDOR_REFERENCE_REQUIRED')
    if proof.get('postgres') != live['postgres'] or proof.get('artifacts') != VENDOR_ARTIFACTS or \
            live.get('vendor_artifacts') != VENDOR_ARTIFACTS:
        raise Blocked('PINNED_VENDOR_IMAGE_OR_ARTIFACT_DRIFT')
    reference = proof.get('reference_database', {})
    actual = live['new'].get('database_identity', {})
    if not re.fullmatch(r'asset_vendor_reference_[0-9a-f]{32}', reference.get('name', '')) or \
            not re.fullmatch(r'[1-9][0-9]*', reference.get('oid', '')) or \
            reference.get('oid') == actual.get('oid') or reference.get('name') == actual.get('name'):
        raise Blocked('INDEPENDENT_VENDOR_REFERENCE_DATABASE_REQUIRED')
    for key in ['owner', 'encoding', 'collation', 'ctype']:
        if reference.get(key) != live['new']['database_info'].get(key):
            raise Blocked('VENDOR_REFERENCE_OWNER_OR_LOCALE_MISMATCH')
    execution = proof.get('execution', {})
    admission = execution.get('admission', {})
    if not isinstance(execution.get('lease_pid'), int) or execution['lease_pid'] < 2 or \
            admission.get('status') != 'ADMITTED' or admission.get('planned_disk_bytes') != 8 * 1024**3 or \
            admission.get('peak_memory_bytes') != 10 * 1024**3 or not isinstance(admission.get('snapshot'), dict):
        raise Blocked('VENDOR_REFERENCE_EXECUTION_EVIDENCE_REQUIRED')
    if not parse_timestamp(proof['started_utc']) <= parse_timestamp(proof['finished_utc']) <= \
            parse_timestamp(live['observed_utc']):
        raise Blocked('VENDOR_REFERENCE_TIME_WINDOW_INVALID')
    vendor = proof.get('vendor', {})
    exts = vendor.get('extensions', [])
    if len(exts) != 6 or {r['name']: r['version'] for r in exts} != VENDOR_EXTENSIONS:
        raise Blocked('VENDOR_REFERENCE_EXACT_SIX_EXTENSIONS_REQUIRED')
    expected_namespace = {'fuzzystrmatch': ('public', True), 'pg_ivm': ('pg_catalog', False),
                          'pg_stat_statements': ('public', True), 'postgis': ('public', False),
                          'postgis_tiger_geocoder': ('tiger', False), 'postgis_topology': ('topology', False)}
    if any((row['namespace'], row['relocatable']) != expected_namespace[row['name']] for row in exts):
        raise Blocked('VENDOR_EXTENSION_NAMESPACE_OR_RELOCATABILITY_MISMATCH')
    expected = {(r['schema'], r['name']): r for r in VENDOR_RELATIONS}
    relations = vendor.get('relations', [])
    if len(relations) != len(expected):
        raise Blocked('VENDOR_REFERENCE_RELATION_SET_MISMATCH')
    for row in relations:
        key = (row['schema'], row['name'])
        if key not in expected or any(row[k] != expected[key][k] for k in ['extension', 'kind']) or \
                not isinstance(row.get('count'), int) or isinstance(row['count'], bool) or row['count'] < 0 or \
                not re.fullmatch('[0-9a-f]{64}', row.get('rows_sha256', '')) or not row.get('columns'):
            raise Blocked('VENDOR_REFERENCE_RELATION_PROOF_INVALID')
        del expected[key]
    # Stable catalog ordering is part of the contract, including NULL versus [].
    if live['new'].get('vendor') != vendor:
        raise Blocked('VENDOR_RELATION_SCHEMA_MEMBERSHIP_OR_SEED_DIGEST_MISMATCH')
    return {r['name']: r['count'] for r in relations if r['schema'] == 'public'}


def read_pinned_json(path, expected_sha256, limit=16 * 1024**2):
    """Local evidence only; caller must explicitly pin each immutable file's bytes."""
    if not re.fullmatch('[0-9a-f]{64}', expected_sha256 or ''):
        raise Blocked('EVIDENCE_BYTE_DIGEST_REQUIRED')
    source = Path(path)
    if source.is_symlink() or not source.is_file() or source.stat().st_size > limit:
        raise Blocked('EVIDENCE_FILE_BOUND_OR_SYMLINK')
    content = source.read_bytes()
    if len(content) > limit or hashlib.sha256(content).hexdigest() != expected_sha256:
        raise Blocked('EVIDENCE_BYTE_DIGEST_MISMATCH')
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise Blocked('DUPLICATE_EVIDENCE_JSON_KEY')
            result[key] = value
        return result
    return json.loads(content.decode('utf-8-sig'), object_pairs_hook=unique)


def preparation_link(packet, sealed, original_digest):
    """The historical receipt has NO OID: mark the later first witness honestly."""
    if set(packet) != {'protocol', 'inspect_receipt', 'preparation_receipt', 'first_oid_evidence'} or \
            packet.get('protocol') != 'knowhub-prepared-reinspection/v1' or sealed.get('reinspection'):
        raise Blocked('EXPLICIT_ORIGINAL_PREPARATION_LINEAGE_REQUIRED')
    evidence = {}
    for key in ['inspect_receipt', 'preparation_receipt', 'first_oid_evidence']:
        item = packet[key]
        if set(item) != {'path', 'sha256'}:
            raise Blocked('EXACT_PREPARATION_EVIDENCE_REFERENCE_REQUIRED')
        evidence[key] = read_pinned_json(item['path'], item['sha256'])
    prior, created, first = (evidence[key] for key in
                             ['inspect_receipt', 'preparation_receipt', 'first_oid_evidence'])
    params, baseline = sealed['params'], sealed['inventory']
    if prior.get('phase') != 'inspect' or prior.get('status') != 'PASS' or \
            prior.get('manifest_sha256') != original_digest or prior.get('run_id') != params['run_id'] or \
            prior.get('proposed_database') != params['new_db'] or baseline['new_db_exists'] or \
            set(baseline['file_states'].values()) != {'absent'} or baseline.get('target'):
        raise Blocked('ORIGINAL_NO_COLLISION_INSPECTION_REQUIRED')
    expected_steps = ['created own new empty directories',
                      'created new template0 database with original owner and locale',
                      'official target-image migration exited zero']
    if created.get('status') != 'BLOCKED' or created.get('safe_code') != 'FRESH_MIGRATION_SCHEMA_MISMATCH' or \
            created.get('steps') != expected_steps or created.get('run_id') != params['run_id'] or \
            created.get('source_sha') != params['old_sha'] or created.get('target_sha') != params['target_sha'] or \
            created.get('admission', {}).get('status') != 'ADMITTED' or not re.fullmatch(
                '[0-9a-f]{64}', created.get('migration_container_id', '')):
        raise Blocked('EXACT_PARTIAL_PREPARATION_RECEIPT_REQUIRED')
    begin, finish = parse_timestamp(created['started_utc']), parse_timestamp(created['finished_utc'])
    if not parse_timestamp(baseline['old']['server_now']) <= begin <= finish <= \
            parse_timestamp(first['observed_utc']):
        raise Blocked('PREPARATION_RECEIPT_TIME_LINEAGE_INVALID')
    witness = first.get('metadata', {}).get(params['new_db'], {}).get('database', {})
    # This is explicitly NOT an OID attested at creation. Root first witnessed
    # it later; linkage also requires unique name, seed window and container.
    oid = str(witness.get('oid', ''))
    if first.get('status') != 'READ_ONLY_VENDOR_EVIDENCE' or first.get('postgres') != baseline['postgres'] or \
            witness.get('name') != params['new_db'] or \
            witness.get('owner') != baseline['old']['database_info']['owner'] or \
            not re.fullmatch('[1-9][0-9]*', oid):
        raise Blocked('FIRST_POST_CREATION_OID_WITNESS_REQUIRED')
    return {'original_manifest_sha256': original_digest,
            'original_issued_utc': baseline['old']['server_now'],
            'creation_started_utc': created['started_utc'], 'creation_finished_utc': created['finished_utc'],
            'migration_container_id': created['migration_container_id'],
            'oid_attestation': 'first_observed_after_creation', 'oid': oid,
            'first_oid_observed_utc': first['observed_utc'],
            'evidence_sha256': {key: packet[key]['sha256'] for key in evidence}}


def validate_prepared_lineage(link, live):
    identity = live['new']['database_identity']
    if identity.get('oid') != link['oid'] or identity.get('name') != live['new']['database_info']['name']:
        raise Blocked('FIRST_OBSERVED_DATABASE_IDENTITY_DRIFT')
    migration = live.get('preparation_migration', {})
    start, finish = parse_timestamp(link['creation_started_utc']), parse_timestamp(link['creation_finished_utc'])
    if migration.get('id') != link['migration_container_id'] or \
            migration.get('image') != live['stage']['images']['app']['id'] or \
            migration.get('exit_code') != 0 or migration.get('running') is not False or \
            migration.get('database') != identity['name'] or migration.get('direction') != 'up':
        raise Blocked('ORIGINAL_SUCCESSFUL_MIGRATION_CONTAINER_REQUIRED')
    if not start <= parse_timestamp(migration['finished_utc']) <= finish:
        raise Blocked('ORIGINAL_MIGRATION_CONTAINER_TIME_MISMATCH')
    # Both fresh-generated timestamps are independently migration-defined.
    stamps = [live['new']['migration_seeds']['model_catalog_configs'][0]['updated_at']]
    stamps += [live['new']['fresh_rollout'][0][key] for key in ['value', 'created_at', 'updated_at']]
    if any(not start <= parse_timestamp(stamp) <= finish for stamp in stamps):
        raise Blocked('ORIGINAL_MIGRATION_SEED_TIME_WINDOW_MISMATCH')


def parse_timestamp(value):
    """Python 3.9-compatible, timezone-aware parsing for every serving timestamp."""
    import datetime
    import re

    if not isinstance(value, str):
        raise ValueError('INVALID_TIMESTAMP')
    value = value[:-1] + '+00:00' if value.endswith('Z') else value
    # Docker uses nanoseconds; Python3.9 accepts only 3/6 fractional digits.
    # Truncate sub-microsecond precision consistently, including expiry values.
    fraction = re.fullmatch(r'(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)\.(\d{1,9})([+-]\d\d:\d\d)', value)
    if fraction:
        value = fraction[1] + '.' + fraction[2][:6].ljust(6, '0') + fraction[3]
    stamp = datetime.datetime.fromisoformat(value)
    if stamp.tzinfo is None or stamp.utcoffset() is None:
        raise ValueError('TIMESTAMP_ZONE_REQUIRED')
    return stamp


def published_bindings(service, default_port):
    """Only Docker's resolved bindings attest a published port; requests may be ephemeral."""
    import ipaddress

    ports = service.get('NetworkSettings', {}).get('Ports')
    if not isinstance(ports, dict):
        raise Blocked('PUBLISHED_PORT_METADATA_UNAVAILABLE')
    key = str(default_port) + '/tcp'
    bindings = ports.get(key)
    requested = (service.get('HostConfig', {}).get('PortBindings') or {}).get(key)
    if requested and not bindings:
        raise Blocked('PUBLISHED_PORT_METADATA_UNAVAILABLE')
    if bindings is None:
        return []
    if not isinstance(bindings, list):
        raise Blocked('PUBLISHED_PORT_METADATA_INVALID')
    resolved = []
    for binding in bindings:
        try:
            raw_address = binding['HostIp']
            if not isinstance(raw_address, str):
                raise ValueError('invalid address')
            address = ipaddress.ip_address(raw_address)
            raw_port = binding['HostPort']
            if not isinstance(raw_port, str) or not raw_port.isascii() or not raw_port.isdecimal():
                raise ValueError('invalid port')
            port = int(raw_port)
            if not 1 <= port <= 65535:
                raise ValueError('invalid port')
        except (KeyError, TypeError, ValueError):
            raise Blocked('PUBLISHED_PORT_METADATA_INVALID') from None
        item = (address, port)
        if item in resolved:
            raise Blocked('PUBLISHED_PORT_METADATA_AMBIGUOUS')
        resolved.append(item)
    return resolved


def service_endpoint(host, port, service, peer, default_port):
    """Resolve Docker aliases only on shared networks, and IP/published endpoints explicitly."""
    import ipaddress

    def normalized(value):
        try:
            address = ipaddress.ip_address(value)
            return str(getattr(address, 'ipv4_mapped', None) or address)
        except ValueError:
            return value.lower().rstrip('.')
    bindings = published_bindings(service, default_port)
    host = normalized(host)
    mapped = []
    for entry in peer.get('HostConfig', {}).get('ExtraHosts') or []:
        alias, separator, address = entry.partition(':')
        if separator and alias.lower().rstrip('.') == host:
            mapped.append(normalized(address.strip('[]')))
    for name, network in service['NetworkSettings']['Networks'].items():
        addresses = [normalized(network.get(key) or '') for key in ['IPAddress', 'GlobalIPv6Address']]
        if (host in addresses or set(mapped) & set(addresses)) and port == default_port:
            return True
        shared = any(item['NetworkID'] == network['NetworkID']
                     for item in (peer['NetworkSettings']['Networks'] or {}).values())
        aliases = {service['Name'].lstrip('/').lower().rstrip('.'),
                   *(v.lower().rstrip('.') for v in network.get('Aliases') or [])}
        if shared and host != 'localhost' and host in aliases and port == default_port:
            return True
    hosts = {host, *mapped}
    if 'host-gateway' in hosts:
        hosts.add('172.30.232.42')
    # No DNS/network request: localhost conservatively represents both standard
    # loopbacks. Each candidate must still match its own published IP family.
    if 'localhost' in hosts:
        hosts.update(['127.0.0.1', '::1'])
    host_network = peer.get('HostConfig', {}).get('NetworkMode') == 'host'
    for value in hosts:
        try:
            address = ipaddress.ip_address(value)
            address = getattr(address, 'ipv4_mapped', None) or address
        except ValueError:
            continue
        if address.is_loopback and not host_network:
            continue
        for bound, published_port in bindings:
            if port != published_port or address.version != bound.version:
                continue
            if address == bound or bound.is_unspecified and (
                    address == ipaddress.ip_address('172.30.232.42') or host_network and address.is_loopback):
                return True
    return False


def classify_consumers(records, pg, redis, old_db, new_db, old_redis_db):
    """Narrow selector inventory, no name heuristics, credentials or task payload output."""
    import shlex
    import urllib.parse

    def endpoint(raw, default_port, url=False, schemes=()):
        parsed = urllib.parse.urlsplit(raw if url else '//' + raw)
        if url and parsed.scheme not in schemes or not parsed.hostname or parsed.fragment:
            raise ValueError('MALFORMED_ENDPOINT_SELECTOR')
        port = parsed.port if parsed.port is not None else default_port
        host = urllib.parse.unquote(parsed.hostname).lower().rstrip('.')
        if any(c.isspace() or c in ',/%@' for c in host):
            raise ValueError('AMBIGUOUS_OR_MALFORMED_ENDPOINT')
        if not 1 <= port <= 65535 or not url and (parsed.path or parsed.query or parsed.username):
            raise ValueError('MALFORMED_ENDPOINT_SELECTOR')
        return parsed, host, port

    result = []
    for record in records:
        values = {}
        for entry in record['Config'].get('Env') or []:
            if entry is None:
                continue
            key, value = entry.split('=', 1)
            if key in values:
                raise ValueError('DUPLICATE_ENDPOINT_SELECTOR')
            values[key] = value
        redis_options, db_options = [], []
        non_postgres_url = False
        for key in ['REDIS_ADDR', 'REDIS_URL']:
            if not values.get(key):
                continue
            parsed, host, port = endpoint(values[key], 6379, key == 'REDIS_URL', ('redis', 'rediss'))
            db = values.get('REDIS_DB') or '0'
            if key == 'REDIS_URL':
                path = urllib.parse.unquote(parsed.path.lstrip('/'))
                query = urllib.parse.parse_qs(parsed.query, keep_blank_values=True)
                if 'db' in query and len(query['db']) != 1:
                    raise ValueError('AMBIGUOUS_REDIS_DATABASE')
                db = query.get('db', [path or '0'])[0]
                if path and 'db' in query and path != db or values.get('REDIS_DB') and values['REDIS_DB'] != db:
                    raise ValueError('AMBIGUOUS_REDIS_DATABASE')
            if not db.isdecimal() or int(db) > 2147483647:
                raise ValueError('MALFORMED_REDIS_DATABASE')
            same = service_endpoint(host, port, redis, record, 6379)
            redis_options.append(('same' if same else (host, port), int(db)))
        for host_key, port_key, db_key in [('DB_HOST', 'DB_PORT', 'DB_NAME'), ('PGHOST', 'PGPORT', 'PGDATABASE')]:
            if values.get(host_key):
                address = values[host_key]
                if ':' in address and not address.startswith('['):
                    address = '[' + address + ']'
                _, host, port = endpoint(address + ':' + (values.get(port_key) or '5432'), 5432)
                db_options.append((host, port, values.get(db_key) or ''))
        for key in ['DATABASE_URL', 'POSTGRES_DSN', 'PGVECTOR_DSN', 'DB_DSN', 'PG_DSN']:
            if not values.get(key):
                continue
            raw = values[key]
            if '://' in raw:
                scheme = urllib.parse.urlsplit(raw).scheme
                if key in ['DATABASE_URL', 'DB_DSN'] and scheme in [
                        'mysql', 'mariadb', 'sqlite', 'sqlite3', 'mongodb', 'mongodb+srv', 'mssql', 'sqlserver']:
                    non_postgres_url = True
                    continue  # a generic selector for another engine is not a PG consumer
                parsed, host, port = endpoint(raw, 5432, True, ('postgres', 'postgresql'))
                query = urllib.parse.parse_qs(parsed.query)
                if any(k in query for k in ['host', 'port', 'dbname', 'database']):
                    raise ValueError('AMBIGUOUS_POSTGRES_SELECTOR')
                db = urllib.parse.unquote(parsed.path.lstrip('/'))
            else:
                fields = [entry.split('=', 1) for entry in shlex.split(raw)]
                if any(len(entry) != 2 for entry in fields) or len(dict(fields)) != len(fields):
                    raise ValueError('MALFORMED_POSTGRES_SELECTOR')
                fields = dict(fields)
                _, host, port = endpoint(fields.get('host', '') + ':' + fields.get('port', '5432'), 5432)
                db = fields.get('dbname', '')
            db_options.append((host, port, db))
        normalized = [('same' if service_endpoint(h, n, pg, record, 5432) else (h, n), db)
                      for h, n, db in db_options]
        if values.get('REDIS_DB') and not redis_options or not db_options and (
                values.get('PGDATABASE') or values.get('DB_NAME') and not non_postgres_url):
            raise ValueError('DATABASE_WITHOUT_ENDPOINT_SELECTOR')
        if len(set(redis_options)) > 1 or len(set(normalized)) > 1:
            raise ValueError('AMBIGUOUS_COMPETING_CONFIGURATION')
        if any(not db for identity, db in normalized if identity == 'same'):
            raise ValueError('UNKNOWN_COMPETING_DATABASE')
        redis_db = next((db for identity, db in redis_options if identity == 'same'), None)
        databases = sorted({db for identity, db in normalized if identity == 'same'})
        result.append({'id': record['Id'], 'name': record['Name'].lstrip('/'), 'running': record['State']['Running'],
                       'redis_db': redis_db, 'databases': databases,
                       'namespace_app': bool(set(databases) & {old_db, new_db} or
                                             redis_db is not None and redis_db == old_redis_db)})
    return result


def consumer_state(consumers, phase, target, target_name, number):
    """Only the exact fully pinned target APP may consume its new namespace at verify."""
    excluded = target.get('Id') if phase == 'verify' and target.get('Name', '').lstrip('/') == target_name else None
    others = [row for row in consumers if not (row['id'] == excluded and row['name'] == target_name)]
    configured = {row['redis_db'] for row in others if row['redis_db'] is not None}
    running = sorted(row['id'] for row in others if row['running'] and (
        row['namespace_app'] or number is not None and row['redis_db'] == number))
    return configured, running


def validate_seeds(new, earliest):
    for table, expected in SEED_ROWS.items():
        rows = new['migration_seeds'][table]
        if len(rows) != 1 or new['all_table_counts'].get(table) != 1:
            raise Blocked('MIGRATION_SEED_SINGLETON_MISMATCH')
        row = dict(rows[0])
        if table == 'model_catalog_configs':
            stamp = row.pop('updated_at', None)
            try:
                if not stamp or not parse_timestamp(earliest) <= parse_timestamp(stamp) <= parse_timestamp(new['server_now']):
                    raise ValueError('timestamp outside preparation')
            except (TypeError, ValueError):
                raise Blocked('MIGRATION_SEED_TIMESTAMP_NOT_FRESH') from None
        if digest(row) != digest(expected):
            raise Blocked('MIGRATION_SEED_SEMANTIC_MISMATCH')
    rollout = new['fresh_rollout']
    if len(rollout) != 1:
        raise Blocked('FRESH_ROLLOUT_SINGLETON_REQUIRED')
    row = dict(rollout[0])
    try:
        stamps = [parse_timestamp(row.pop(key))
                  for key in ['value', 'created_at', 'updated_at']]
        if len(set(stamps)) != 1 or not parse_timestamp(earliest) <= stamps[0] <= parse_timestamp(new['server_now']):
            raise Blocked('FRESH_ROLLOUT_TIMESTAMP_MISMATCH')
    except (KeyError, ValueError, TypeError, AttributeError):
        raise Blocked('FRESH_ROLLOUT_TIMESTAMP_MISMATCH') from None
    if row != {'key': 'usage.analytics.mcp_server_collecting_since', 'value_type': 'string', 'category': 'internal',
               'description': 'Go MCP server collection rollout epoch', 'is_secret': False,
               'requires_restart': False, 'last_modified_by': ''}:
        raise Blocked('FRESH_ROLLOUT_SEMANTIC_MISMATCH')


def rewrite_isolation_hostconfig(original, changes, create_only=False):
    """Pure exact delta for BOTH Docker mount representations; never creates anything."""
    import copy
    import posixpath

    controlled = {'/data/files', '/data/feishu-staging', '/tmp/docreader'}
    configs = {'/app/config/config.yaml', '/app/config/builtin_models.yaml'}
    if not isinstance(changes, dict) or not set(changes) <= controlled:
        raise Blocked('UNREVIEWED_BIND_DELTA_DESTINATION')
    for delta in changes.values():
        if set(delta) != {'old', 'new'} or delta['old'] == delta['new'] or any(
                not isinstance(value, str) or not value.startswith('/') or ':' in value or
                posixpath.normpath(value) != value for value in delta.values()):
            raise Blocked('BIND_DELTA_PATH_INVALID')
    result = copy.deepcopy(original)
    seen, rewritten = set(), set()

    def replace(source, destination):
        if destination in seen or destination not in controlled | configs:
            raise Blocked('DUPLICATE_OR_UNREVIEWED_MOUNT_DESTINATION')
        seen.add(destination)
        if destination in controlled and destination not in changes:
            raise Blocked('UNDECLARED_CONTROLLED_MOUNT')
        if destination in changes:
            if source != changes[destination]['old']:
                raise Blocked('ORIGINAL_HOST_BIND_SOURCE_DRIFT')
            rewritten.add(destination)
            return changes[destination]['new']
        if source in {delta['old'] for delta in changes.values()}:
            raise Blocked('OLD_BIND_SOURCE_AT_UNREVIEWED_DESTINATION')
        return source

    for index, binding in enumerate(result.get('Binds') or []):
        if not isinstance(binding, str) or len(binding.split(':')) not in [2, 3]:
            raise Blocked('HOST_BIND_SYNTAX_INVALID')
        source, destination, *mode = binding.split(':')
        result['Binds'][index] = ':'.join([replace(source, destination), destination, *mode])
    for mount in result.get('Mounts') or []:
        if not isinstance(mount, dict) or mount.get('Type') != 'bind':
            raise Blocked('HOST_TYPED_MOUNT_MUST_BE_BIND')
        mount['Source'] = replace(mount.get('Source'), mount.get('Target'))
    if rewritten != set(changes):
        raise Blocked('INCOMPLETE_BIND_DELTA_APPLICATION')
    if create_only:
        result['RestartPolicy'] = {'Name': 'no', 'MaximumRetryCount': 0}
    return result


def verify_isolation_mounts(prior, target, changes, create_only=False):
    """Compare Docker's ACTUAL resolved mounts as well as its creation descriptor."""
    import copy

    expected = copy.deepcopy(prior['Mounts'])
    seen = set()
    for mount in expected:
        destination = mount['Destination']
        if destination in seen:
            raise Blocked('DUPLICATE_RESOLVED_MOUNT_DESTINATION')
        seen.add(destination)
        if destination in changes:
            if mount['Type'] != 'bind' or mount['Source'] != changes[destination]['old']:
                raise Blocked('ORIGINAL_RESOLVED_BIND_SOURCE_DRIFT')
            mount['Source'] = changes[destination]['new']
    if not set(changes) <= seen or len({m['Destination'] for m in target['Mounts']}) != len(target['Mounts']):
        raise Blocked('INCOMPLETE_OR_DUPLICATE_RESOLVED_MOUNTS')
    if sorted(target['Mounts'], key=lambda m: m['Destination']) != sorted(expected, key=lambda m: m['Destination']):
        raise Blocked('TARGET_EXACT_FILE_MOUNT_DELTA_MISMATCH')
    if target['HostConfig'] != rewrite_isolation_hostconfig(prior['HostConfig'], changes, create_only=create_only):
        raise Blocked('TARGET_HOST_NETWORK_SECURITY_RESOURCE_OR_BIND_SETTINGS_DRIFT')


def pre_start_mount_gate(prior, created, changes, expected_config, expected_image, target_name,
                         create_only=False, network_records=None):
    """Root calls after CREATE/NETWORK CONNECT, strictly BEFORE its first START."""
    state = created['State']
    if state.get('Running') is not False or state.get('Status') != 'created' or state.get('Pid') != 0 or \
            created.get('RestartCount') != 0 or not re.fullmatch(
                r'0001-01-01T00:00:00(?:\.0{1,9})?Z', state.get('StartedAt', '')):
        raise Blocked('TARGET_MUST_BE_CREATED_NEVER_STARTED')
    if not re.fullmatch('[0-9a-f]{64}', created.get('Id', '')) or created['Image'] != expected_image or \
            created['Name'].lstrip('/') != target_name:
        raise Blocked('TARGET_PRE_START_IDENTITY_MISMATCH')
    expected, actual = dict(expected_config), dict(created['Config'])
    expected.pop('Hostname', None)
    actual.pop('Hostname', None)
    for config in [expected, actual]:
        if 'Env' in config:
            config['Env'] = sorted(config['Env'])
    if actual != expected:
        raise Blocked('TARGET_PRE_START_CONFIG_MISMATCH')
    verify_isolation_mounts(prior, created, changes, create_only=create_only)
    if set(created['NetworkSettings']['Networks']) != set(prior['NetworkSettings']['Networks']):
        raise Blocked('TARGET_PRE_START_NETWORK_MISMATCH')
    if network_records is not None:
        if not isinstance(network_records, dict) or set(network_records) != set(prior['NetworkSettings']['Networks']):
            raise Blocked('EXACT_INDEPENDENT_CREATED_NETWORK_PROOF_REQUIRED')
        ids = set()
        for name, record in network_records.items():
            if not isinstance(record, dict) or record.get('Name') != name or not re.fullmatch(
                    '[0-9a-f]{64}', record.get('Id', '')) or record['Id'] in ids or \
                    record['Id'] != prior['NetworkSettings']['Networks'][name]['NetworkID']:
                raise Blocked('INDEPENDENT_CREATED_NETWORK_IDENTITY_MISMATCH')
            ids.add(record['Id'])
    for network, attached in created['NetworkSettings']['Networks'].items():
        original = prior['NetworkSettings']['Networks'][network]
        if not re.fullmatch('[0-9a-f]{64}', original.get('NetworkID', '')):
            raise Blocked('TARGET_PRE_START_BASELINE_NETWORK_ID_REQUIRED')
        def aliases(entry):
            return {value for value in entry.get('Aliases') or [] if not re.fullmatch('[0-9a-f]{12,64}', value)}
        endpoint_id = attached.get('NetworkID')
        if endpoint_id != original['NetworkID'] and (endpoint_id != '' or network_records is None):
            raise Blocked('TARGET_PRE_START_NETWORK_MISMATCH')
        if aliases(attached) != aliases(original) | {target_name}:
            raise Blocked('TARGET_PRE_START_NETWORK_MISMATCH')


MOUNT_INCIDENT_APP1 = '6b1403bddacbee2a0b9442bf0a5bb91831611942127e273db4cfcba982c761bd'
MOUNT_INCIDENT_MANIFEST = '7603d4b1c8d043209a2aab1826eb2aa9665cba5758b7f8fdbc399f2e6830198b'
MOUNT_INCIDENT_CONTAINED = '2026-12-16T02:15:33.240708+00:00'
MOUNT_INCIDENT_EVIDENCE_NAME = 'knowhub-isolated-app-63ffa22bc237-incident-20261216'
MOUNT_INCIDENT_FILES = {
    'failure_receipt': '385392fe9e9d33005cff94a21854543f3746ef6b714c137ba3e475e8c992be4b',
    'failure_observation': '6ef400e02be2ab5ea168915c084f6c0aea15178c0eb366cc0a0bd96e0a56632c',
    'containment_receipt': '09d0ed03436793854e455cf1e3b2dbdf3048edad3769abb6a639797f5ec28418',
    'forensic_observation': '7d86dac569409aebb5336e568eda89f2497a18045dec3720d3e82300fc1df8f5',
    'forensic_receipt': 'd527072547e9bb1977ac9ac03f05746c690c85d4b1ba7d73f377bd19d23fc29c',
}


def load_mount_incident(packet, sealed, original_manifest_digest, decrypt_bytes):
    """PRIVATE context for this exact incident; no renewal or generic repair capability."""
    import datetime
    import stat

    if set(packet) != {'protocol', 'original_manifest_sha256', 'app1_evidence_name', *MOUNT_INCIDENT_FILES} or \
            packet['protocol'] != 'knowhub-mount-incident/v1' or \
            packet['original_manifest_sha256'] != original_manifest_digest or \
            original_manifest_digest != MOUNT_INCIDENT_MANIFEST or digest(sealed) != original_manifest_digest or \
            packet['app1_evidence_name'] != MOUNT_INCIDENT_EVIDENCE_NAME or sealed.get('mount_incident'):
        raise Blocked('EXACT_ORIGINAL_MOUNT_INCIDENT_REQUIRED')
    records = {}
    for key, expected_hash in MOUNT_INCIDENT_FILES.items():
        item = packet[key]
        if set(item) != {'path', 'sha256'} or item['sha256'] != expected_hash:
            raise Blocked('IMMUTABLE_MOUNT_INCIDENT_ARTIFACT_REQUIRED')
        if key.endswith('_observation'):
            path = Path(item['path'])
            if path.is_symlink() or path.stat().st_size > 16 * 1024**2:
                raise Blocked('MOUNT_INCIDENT_ARTIFACT_BOUND')
            raw = path.read_bytes()
            if hashlib.sha256(raw).hexdigest() != expected_hash:
                raise Blocked('MOUNT_INCIDENT_ARTIFACT_DIGEST_MISMATCH')
            records[key] = json.loads(decrypt_bytes(raw))
        else:
            records[key] = read_pinned_json(item['path'], expected_hash)
    failure, observed, contained, audit, public_audit = (records[key] for key in MOUNT_INCIDENT_FILES)
    baseline = sealed['inventory']
    app = observed['target']['app']
    if failure.get('phase') != 'verify' or failure.get('status') != 'BLOCKED' or \
            failure.get('code') != 'TARGET_EXACT_FILE_MOUNT_DELTA_MISMATCH' or \
            Path(failure['private_observation']).resolve() != Path(packet['failure_observation']['path']).resolve() or \
            app['Id'] != MOUNT_INCIDENT_APP1 or app['Image'] != baseline['stage']['images']['app']['id'] or \
            observed['new']['database_identity'] != sealed['prepared_identity'] or \
            observed['postgres'] != baseline['postgres'] or observed['config_file_sha256'] != baseline['config_file_sha256']:
        raise Blocked('MOUNT_INCIDENT_FAILURE_LINEAGE_MISMATCH')
    if contained.get('status') != 'CONTAINED' or contained.get('id') != app['Id'] or \
            contained.get('running') is not False or contained.get('restart') != 'no' or \
            contained.get('finished_utc') != MOUNT_INCIDENT_CONTAINED:
        raise Blocked('EXACT_MOUNT_INCIDENT_CONTAINMENT_REQUIRED')
    start, stop = parse_timestamp(app['State']['StartedAt']), parse_timestamp(MOUNT_INCIDENT_CONTAINED)
    if not start <= parse_timestamp(observed['observed_utc']) <= stop <= parse_timestamp(audit['observed_utc']):
        raise Blocked('MOUNT_INCIDENT_TIMELINE_INVALID')
    if audit.get('status') != 'COLLECTED' or public_audit.get('status') != 'COLLECTED' or \
            public_audit.get('private_sha256') != packet['forensic_observation']['sha256'] or \
            audit['containers']['app']['Id'] != app['Id'] or audit['containers']['app']['State']['Running'] is not False:
        raise Blocked('MOUNT_INCIDENT_FORENSIC_COLLECTION_REQUIRED')
    expected_roots = {
        'old_files': baseline['bind_deltas']['app']['/data/files']['old'],
        'old_staging': baseline['bind_deltas']['app']['/data/feishu-staging']['old'],
        'old_app_docreader': baseline['bind_deltas']['app']['/tmp/docreader']['old'],
        'old_docreader': baseline['bind_deltas']['docreader']['/tmp/docreader']['old'],
        **{'new_' + key: value for key, value in baseline['file_roots'].items()},
    }
    if set(audit['trees']) != set(expected_roots):
        raise Blocked('MOUNT_INCIDENT_FORENSIC_ROOT_SET_MISMATCH')
    for key, root in expected_roots.items():
        tree = audit['trees'][key]
        if tree['root'] != root or tree['status'] != 'SCANNED_NOATIME' or \
                not stat.S_ISDIR(tree['metadata']['mode']) or len(tree['entries']) > 4096 or \
                key.startswith('new_') and tree['entries']:
            raise Blocked('MOUNT_INCIDENT_FORENSIC_TREE_MISMATCH')
    validate_startup_usage_marker('verify', observed['new'], observed['target'])
    if parse_timestamp(observed['new']['startup_usage_marker'][0]['value']) > stop:
        raise Blocked('MOUNT_INCIDENT_T1_AFTER_CONTAINMENT')
    return {'original_manifest_sha256': original_manifest_digest, 'incident_packet_sha256': digest(packet),
            'app1': app, 'app1_evidence_name': MOUNT_INCIDENT_EVIDENCE_NAME,
            'contained_record': audit['containers']['app'], 'contained_utc': MOUNT_INCIDENT_CONTAINED,
            'deadline_utc': (stop + datetime.timedelta(hours=1)).isoformat(),
            'startup_usage_marker': observed['new']['startup_usage_marker'],
            'evidence_sha256': dict(MOUNT_INCIDENT_FILES), 'historical_full_tree_bytes': 'NOT_PROVEN'}


def mounts_equal_by_destination(expected, actual):
    """Ignore only list order, retaining every mount field and refusing duplicates."""
    import json

    def ordered(rows):
        if not isinstance(rows, list):
            raise Blocked('MALFORMED_RETAINED_MOUNT_METADATA')
        seen = set()
        for row in rows:
            if not isinstance(row, dict) or not isinstance(row.get('Destination'), str) or \
                    not row['Destination'].startswith('/'):
                raise Blocked('MALFORMED_RETAINED_MOUNT_METADATA')
            if row['Destination'] in seen:
                raise Blocked('DUPLICATE_RETAINED_MOUNT_DESTINATION')
            seen.add(row['Destination'])
        try:
            return json.dumps(sorted(rows, key=lambda row: row['Destination']),
                              sort_keys=True, separators=(',', ':'), allow_nan=False)
        except (TypeError, ValueError):
            raise Blocked('MALFORMED_RETAINED_MOUNT_METADATA') from None

    return ordered(expected) == ordered(actual)


def validate_mount_incident_current(sealed, live):
    """Validate actual retained APP1 and fresh current authority, never its old mounts as safe."""
    import copy

    incident = sealed.get('mount_incident')
    if not incident or incident['original_manifest_sha256'] != MOUNT_INCIDENT_MANIFEST or \
            incident['contained_utc'] != MOUNT_INCIDENT_CONTAINED or \
            incident['evidence_sha256'] != MOUNT_INCIDENT_FILES or \
            incident['historical_full_tree_bytes'] != 'NOT_PROVEN':
        raise Blocked('LINKED_CREATE_ONLY_MOUNT_INCIDENT_REQUIRED')
    now = max(parse_timestamp(live['observed_utc']), parse_timestamp(live['old']['server_now']))
    authorized = sealed.get('app2_clearance')
    if authorized:
        validate_app2_clearance(authorized, live)
    limit = AUTHORIZED_APP2_DEADLINE if authorized else incident['deadline_utc']
    if not parse_timestamp(incident['contained_utc']) <= now <= parse_timestamp(limit) or \
            parse_timestamp(incident['deadline_utc']) - parse_timestamp(incident['contained_utc']) != datetime.timedelta(hours=1):
        raise Blocked('FIXED_MOUNT_REPAIR_DEADLINE_EXPIRED')
    admission = live.get('resource_admission', {})
    if admission.get('status') != 'ADMITTED' or admission.get('planned_disk_bytes') != 8 * 1024**3 or \
            admission.get('peak_memory_bytes') != 10 * 1024**3 or not isinstance(live.get('execution_lease_pid'), int) or \
            live['execution_lease_pid'] < 2 or not 0 <= (now - parse_timestamp(
                admission['snapshot']['observed_utc'])).total_seconds() <= 180:
        raise Blocked('FRESH_MOUNT_REPAIR_ADMISSION_AND_LEASE_REQUIRED')
    # auth_checks below also validates all role/tenant/identity rows; do not
    # reuse original token/session expiry as authority for this incident.
    if any(parse_timestamp(row['expires_at']) <= now for table in ['auth_tokens', 'source_id_sessions']
           for row in live['old'][table]):
        raise Blocked('CURRENT_MOUNT_REPAIR_AUTHORITY_EXPIRED')
    app = live.get('incident_app') or live['target'].get('app', {})
    original = incident['app1']
    expected_host = copy.deepcopy(original['HostConfig'])
    expected_host['RestartPolicy'] = {'Name': 'no', 'MaximumRetryCount': 0}
    if app.get('Id') != MOUNT_INCIDENT_APP1 or app['Image'] != original['Image'] or \
            app['Name'].lstrip('/') not in {original['Name'].lstrip('/'), incident['app1_evidence_name']} or \
            app['State']['Running'] is not False or app['State']['StartedAt'] != original['State']['StartedAt'] or \
            app['State']['FinishedAt'] != incident['contained_record']['State']['FinishedAt'] or \
            app['Config'] != original['Config'] or app['HostConfig'] != expected_host or \
            not mounts_equal_by_destination(original['Mounts'], app['Mounts']):
        raise Blocked('RETAINED_CONTAINED_APP1_DRIFT')
    if live['new']['startup_usage_marker'] != incident['startup_usage_marker']:
        raise Blocked('ORIGINAL_T1_STARTUP_MARKER_DRIFT')
    matches = [row for row in live['redis']['consumers'] if row['id'] == app['Id']]
    if len(matches) != 1 or matches[0]['name'] != app['Name'].lstrip('/') or matches[0]['running']:
        raise Blocked('EXACT_CONTAINED_APP1_CONSUMER_REQUIRED')
    return incident


def attest_mount_repair(sealed, live, incident):
    """Fresh CREATE-only proof. PRIVATE incident context is never public clearance."""
    import copy

    if digest(sealed) != MOUNT_INCIDENT_MANIFEST:
        raise Blocked('ORIGINAL_INCIDENT_MANIFEST_DRIFT')
    scoped = copy.deepcopy(sealed)
    scoped['mount_incident'] = incident
    validate('attest-mount-repair', scoped, live)
    target = live['target'].get('app')
    replacement = target['Id'] if target and target['Id'] != MOUNT_INCIDENT_APP1 else None
    return {'protocol': 'knowhub-create-only-mount-repair/v1',
            'original_manifest_sha256': incident['original_manifest_sha256'],
            'incident_packet_sha256': incident['incident_packet_sha256'],
            'app1_id': MOUNT_INCIDENT_APP1, 'app1_evidence_name': incident['app1_evidence_name'],
            'deadline_utc': incident['deadline_utc'], 'validated_utc': live['observed_utc'],
            'replacement_id': replacement, 'allowed_operations': ['CREATE_ONLY'],
            'start_allowed': False, 'business_resume_allowed': False,
            'historical_full_tree_bytes': 'NOT_PROVEN',
            'original_restart_policy': sealed['inventory']['components']['app']['HostConfig']['RestartPolicy'],
            'provisional_restart_policy': {'Name': 'no', 'MaximumRetryCount': 0}}


AUTHORIZED_APP2_ID = '400ed3efa26adb602f4cc1808104b992f782c730d73731f207c2a17153453cc3'
AUTHORIZED_APP2_DEADLINE = '2026-12-16T03:40:00+00:00'
AUTHORIZED_APP2_INSTRUCTION = '接受这个限制，启动隔离应用，继续验收，旧数据保持只读。'
AUTHORIZED_APP2_RECEIPT_HASH = '40735e685fb41b36e6db6183e1c153325930968d1c09bcd73200858ee2170b30'


def load_app2_start_clearance(packet, sealed, incident):
    """A distinct exact user-authorized operation; old CREATE_ONLY proof stays false."""
    if set(packet) != {'protocol', 'user_instruction', 'app2_id', 'source_sha', 'deadline_utc', 'last_attestation'} or \
            packet['protocol'] != 'knowhub-authorized-app2/v1' or \
            packet['user_instruction'] != AUTHORIZED_APP2_INSTRUCTION or packet['app2_id'] != AUTHORIZED_APP2_ID or \
            packet['source_sha'] != '3d42dd733d32f8f0dd7cd468f1717291251484ca' or \
            packet['deadline_utc'] != AUTHORIZED_APP2_DEADLINE or digest(sealed) != MOUNT_INCIDENT_MANIFEST or \
            incident['original_manifest_sha256'] != MOUNT_INCIDENT_MANIFEST:
        raise Blocked('EXACT_USER_AUTHORIZED_APP2_CLEARANCE_REQUIRED')
    ref = packet['last_attestation']
    if set(ref) != {'path', 'sha256'} or ref['sha256'] != AUTHORIZED_APP2_RECEIPT_HASH:
        raise Blocked('PINNED_APP2_CREATED_ATTESTATION_REQUIRED')
    receipt = read_pinned_json(ref['path'], ref['sha256'])
    prior = receipt['attestation']['repair_attestation']
    if receipt['attestation']['status'] != 'PASS' or prior['replacement_id'] != AUTHORIZED_APP2_ID or \
            prior['start_allowed'] is not False or prior['original_manifest_sha256'] != MOUNT_INCIDENT_MANIFEST or \
            prior['incident_packet_sha256'] != incident['incident_packet_sha256']:
        raise Blocked('APP2_CREATED_ATTESTATION_LINEAGE_MISMATCH')
    return {'protocol': packet['protocol'], 'app2_id': AUTHORIZED_APP2_ID,
            'source_sha': packet['source_sha'], 'deadline_utc': AUTHORIZED_APP2_DEADLINE,
            'accepted_historical_limits': True, 'historical_full_tree_bytes': 'NOT_PROVEN',
            'user_instruction': AUTHORIZED_APP2_INSTRUCTION,
            'last_attestation_sha256': AUTHORIZED_APP2_RECEIPT_HASH}


def validate_app2_clearance(clearance, live):
    if not clearance or clearance.get('protocol') != 'knowhub-authorized-app2/v1' or \
            clearance.get('app2_id') != AUTHORIZED_APP2_ID or \
            clearance.get('deadline_utc') != AUTHORIZED_APP2_DEADLINE or \
            clearance.get('source_sha') != '3d42dd733d32f8f0dd7cd468f1717291251484ca' or \
            clearance.get('user_instruction') != AUTHORIZED_APP2_INSTRUCTION or \
            clearance.get('last_attestation_sha256') != AUTHORIZED_APP2_RECEIPT_HASH or \
            clearance.get('accepted_historical_limits') is not True or \
            clearance.get('historical_full_tree_bytes') != 'NOT_PROVEN':
        raise Blocked('EXACT_USER_AUTHORIZED_APP2_CLEARANCE_REQUIRED')
    now = max(parse_timestamp(live['observed_utc']), parse_timestamp(live['old']['server_now']))
    if not parse_timestamp('2026-12-16T03:06:57.073871+00:00') <= now <= parse_timestamp(AUTHORIZED_APP2_DEADLINE):
        raise Blocked('AUTHORIZED_APP2_OPERATION_WINDOW_EXPIRED')
    target = live['target'].get('app', {})
    if target.get('Id') != AUTHORIZED_APP2_ID or target.get('HostConfig', {}).get('RestartPolicy') != \
            {'Name': 'no', 'MaximumRetryCount': 0}:
        raise Blocked('EXACT_APP2_WITH_RESTART_DISABLED_REQUIRED')


def attest_authorized_app2(sealed, live, incident, clearance, phase='authorize-app2-start'):
    import copy

    if phase not in ['authorize-app2-start', 'verify-authorized-app2'] or digest(sealed) != MOUNT_INCIDENT_MANIFEST:
        raise Blocked('EXACT_AUTHORIZED_APP2_PHASE_REQUIRED')
    scoped = copy.deepcopy(sealed)
    scoped['mount_incident'], scoped['app2_clearance'] = incident, clearance
    validate(phase, scoped, live)
    return {'protocol': 'knowhub-authorized-app2-operation/v1', 'app2_id': AUTHORIZED_APP2_ID,
            'deadline_utc': AUTHORIZED_APP2_DEADLINE, 'validated_utc': live['observed_utc'],
            'source_sha': clearance['source_sha'], 'last_attestation_sha256': AUTHORIZED_APP2_RECEIPT_HASH,
            'operation': 'START' if phase == 'authorize-app2-start' else 'VERIFY',
            'accepted_historical_limits': True, 'historical_full_tree_bytes': 'NOT_PROVEN'}


def assert_authorized_app2_operation(proof, operation):
    now = datetime.datetime.now(datetime.timezone.utc)
    if operation not in ['START', 'VERIFY'] or proof.get('protocol') != 'knowhub-authorized-app2-operation/v1' or \
            proof.get('operation') != operation or proof.get('app2_id') != AUTHORIZED_APP2_ID or \
            proof.get('deadline_utc') != AUTHORIZED_APP2_DEADLINE or \
            proof.get('source_sha') != '3d42dd733d32f8f0dd7cd468f1717291251484ca' or \
            proof.get('last_attestation_sha256') != AUTHORIZED_APP2_RECEIPT_HASH or \
            proof.get('accepted_historical_limits') is not True or \
            proof.get('historical_full_tree_bytes') != 'NOT_PROVEN' or \
            now > parse_timestamp(AUTHORIZED_APP2_DEADLINE) or \
            not 0 <= (now - parse_timestamp(proof['validated_utc'])).total_seconds() <= 120:
        raise Blocked('FRESH_EXACT_AUTHORIZED_APP2_OPERATION_REQUIRED')


def assert_mount_repair_operation(attestation, operation):
    """No user clearance exists for START; even a forged operation list cannot grant it."""
    now = datetime.datetime.now(datetime.timezone.utc)
    fixed = parse_timestamp(MOUNT_INCIDENT_CONTAINED) + datetime.timedelta(hours=1)
    if operation != 'CREATE_ONLY':
        raise Blocked('MOUNT_REPAIR_START_OR_BUSINESS_CLEARANCE_NOT_GRANTED')
    if attestation.get('protocol') != 'knowhub-create-only-mount-repair/v1' or \
            attestation.get('original_manifest_sha256') != MOUNT_INCIDENT_MANIFEST or \
            attestation.get('app1_id') != MOUNT_INCIDENT_APP1 or attestation.get('replacement_id') is not None or \
            attestation.get('allowed_operations') != ['CREATE_ONLY'] or attestation.get('start_allowed') is not False or \
            attestation.get('business_resume_allowed') is not False or \
            attestation.get('historical_full_tree_bytes') != 'NOT_PROVEN' or \
            parse_timestamp(attestation['deadline_utc']) != fixed or not now <= fixed or \
            not 0 <= (now - parse_timestamp(attestation['validated_utc'])).total_seconds() <= 120:
        raise Blocked('FRESH_EXACT_CREATE_ONLY_ATTESTATION_REQUIRED')


def verify_builtin_api_key_reseal(phase, expected, actual, sealed, live):
    """Authenticate the sole source-proven YAML builtin's startup API-key reseal.

    ModelParameters.Value uses enc:v1: raw-URL-base64(nonce12|GCM ciphertext/tag).
    Decrypted bytes never enter model rows, digests, receipts or error messages.
    """
    import base64
    import hmac

    def exact(left, right):
        if type(left) is not type(right):
            return False
        if isinstance(left, dict):
            return left.keys() == right.keys() and all(exact(left[k], right[k]) for k in left)
        if isinstance(left, list):
            return len(left) == len(right) and all(exact(a, b) for a, b in zip(left, right))
        return left == right

    if phase != 'verify' or not isinstance(expected, list) or not isinstance(actual, list) or \
            not 1 <= len(expected) == len(actual) <= 64:
        return False
    left = {row['id']: row for row in expected}
    right = {row['id']: row for row in actual}
    if len(left) != len(expected) or len(right) != len(actual) or left.keys() != right.keys():
        return False
    changed = [key for key in left if not exact(left[key], right[key])]
    if len(changed) != 1 or hashlib.sha256(changed[0].encode()).hexdigest() != \
            '68639ce734683a4f2c922578fe3cfbe47f83658683f4eac6d332d7ad72304637':
        return False
    rows = [left[changed[0]], right[changed[0]]]
    if any(row.get('is_builtin') is not True or row.get('managed_by') != 'yaml' for row in rows):
        return False
    rest, encrypted = [], []
    for row in rows:
        projection = dict(row)
        parameters = dict(projection.pop('parameters'))
        encrypted.append(parameters.pop('api_key', None))
        rest.append((projection, parameters))
    if not exact(rest[0][0], rest[1][0]) or not exact(rest[0][1], rest[1][1]):
        return False
    baseline = sealed['inventory']
    target = live['target'].get('app')
    if target is None and sealed.get('mount_incident'):
        target = live.get('incident_app')
    if target is None:
        raise Blocked('MODEL_RESEAL_SOURCE_PIN_MISMATCH')
    if live['config_file_sha256'] != baseline['config_file_sha256'] or \
            '/app/config/builtin_models.yaml' not in baseline['config_file_sha256'] or \
            target['Image'] != live['stage']['images']['app']['id'] or \
            target['Config']['Labels'].get('knowhub.asset-application') != sealed['params']['target_sha']:
        raise Blocked('MODEL_RESEAL_SOURCE_PIN_MISMATCH')
    keys = []
    for record in [baseline['components']['app'], live['components']['app'], target]:
        selected = [value.partition('=')[2] for value in record['Config']['Env']
                    if value.partition('=')[0] == 'SYSTEM_AES_KEY']
        if len(selected) != 1 or len(selected[0].encode()) != 32:
            raise Blocked('MODEL_RESEAL_KEY_PIN_REQUIRED')
        keys.append(selected[0].encode())
    if not all(hmac.compare_digest(keys[0], key) for key in keys[1:]):
        raise Blocked('MODEL_RESEAL_KEY_PIN_MISMATCH')
    try:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM

        cipher = AESGCM(keys[0])
        plaintexts = []
        for value in encrypted:
            if not isinstance(value, str) or not re.fullmatch(r'enc:v1:[A-Za-z0-9_-]{38,16384}', value):
                raise ValueError('invalid envelope')
            encoded = value[len('enc:v1:'):]
            payload = base64.b64decode(encoded + '=' * (-len(encoded) % 4), altchars=b'-_', validate=True)
            if len(payload) < 28 or base64.urlsafe_b64encode(payload).decode().rstrip('=') != encoded:
                raise ValueError('invalid envelope')
            plaintexts.append(cipher.decrypt(payload[:12], payload[12:], None))
        return bool(plaintexts[0]) and hmac.compare_digest(plaintexts[0], plaintexts[1])
    except Exception:
        raise Blocked('MODEL_RESEAL_AUTHENTICATION_FAILED') from None


def validate_startup_usage_marker(phase, new, target):
    """Only EnsureCollectingSince's exact fresh constructor row is authorized."""
    key = 'usage.analytics.collecting_since'
    rows = new.get('startup_usage_marker', [])
    if not isinstance(rows, list):
        raise Blocked('EXACT_USAGE_STARTUP_MARKER_REQUIRED')
    if phase != 'verify':
        if rows:
            raise Blocked('USAGE_STARTUP_MARKER_FORBIDDEN_BEFORE_START')
        return
    if len(rows) != 1 or not isinstance(rows[0], dict) or key not in new['extra_setting_keys']:
        raise Blocked('EXACT_USAGE_STARTUP_MARKER_REQUIRED')
    row = dict(rows[0])
    identifier = row.pop('id', None)
    if type(identifier) is not int or not 0 < identifier < 2**64:
        raise Blocked('USAGE_STARTUP_MARKER_ID_INVALID')
    try:
        value = row.pop('value')
        # Go UTC RFC3339Nano omits fractional trailing zeros. PostgreSQL's
        # timestamps retain microseconds; parse_timestamp truncates nanos.
        if not isinstance(value, str) or not re.fullmatch(
                r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{0,8}[1-9])?Z', value):
            raise ValueError('noncanonical UTC timestamp')
        stamps = [parse_timestamp(value)] + [parse_timestamp(row.pop(field))
                                           for field in ['created_at', 'updated_at']]
        if len(set(stamps)) != 1 or not parse_timestamp(target['app']['State']['StartedAt']) <= \
                stamps[0] <= parse_timestamp(new['server_now']):
            raise ValueError('timestamp outside current startup')
    except (KeyError, TypeError, ValueError, AttributeError):
        raise Blocked('USAGE_STARTUP_MARKER_TIMESTAMP_MISMATCH') from None
    if digest(row) != digest({'key': key, 'value_type': 'string', 'category': 'internal',
                             'description': 'Internal Usage Analytics collection epoch.',
                             'is_secret': False, 'requires_restart': False, 'last_modified_by': ''}):
        raise Blocked('USAGE_STARTUP_MARKER_SEMANTIC_MISMATCH')


def target_executable_digest(run, record):
    """Read the running executable as the source-pinned, unprivileged PID1 user.

    docker-entrypoint.sh execs gosu appuser; Docker Config.User remains root.
    A root exec need not have ptrace-read access to appuser's /proc/1/exe.
    Never change capabilities/security or substitute an installed file hash.
    """
    import re

    identity = record.get('Id', '')
    if not re.fullmatch('[0-9a-f]{64}', identity) or not record.get('State', {}).get('Running'):
        raise Blocked('RUNNING_TARGET_EXECUTABLE_IDENTITY_REQUIRED')
    status = run(['docker', 'exec', identity, 'cat', '/proc/1/status'])
    if len(status) > 32768:
        raise Blocked('TARGET_PROCESS_STATUS_BOUND')
    try:
        lines = status.decode('ascii').splitlines()
    except UnicodeDecodeError:
        raise Blocked('TARGET_PROCESS_STATUS_ENCODING_INVALID') from None
    fields = {}
    for line in lines:
        key, separator, value = line.partition(':')
        if separator and key in ['Name', 'Uid', 'Gid']:
            if key in fields:
                raise Blocked('DUPLICATE_TARGET_PROCESS_IDENTITY')
            fields[key] = value.strip()
    if fields.get('Name') != 'WeKnora' or any(
            not re.fullmatch(r'1000[ \t]+1000[ \t]+1000[ \t]+1000', fields.get(key, ''))
            for key in ['Uid', 'Gid']):
        raise Blocked('SOURCE_PINNED_APPUSER_PROCESS_REQUIRED')
    result = run(['docker', 'exec', '--user', '1000:1000', identity, 'sha256sum', '/proc/1/exe'])
    if len(result) > 256 or not re.fullmatch(rb'[0-9a-f]{64}  /proc/1/exe\n', result):
        raise Blocked('RUNNING_EXECUTABLE_DIGEST_INVALID')
    return result[:64].decode('ascii')


def target_ready(record):
    declared = (record.get('Config', {}).get('Healthcheck') or {}).get('Test')
    health = record.get('State', {}).get('Health')
    if not record['State']['Running'] or (health is not None or declared and declared[0] != 'NONE') and (
            not health or health.get('Status') != 'healthy'):
        raise Blocked('TARGET_CONTAINER_NOT_READY')


def validate_file_policy(live, phase):
    if not live['new_db_exists'] or set(live['file_states']) != {'files', 'feishu-staging', 'docreader'}:
        raise Blocked('FRESH_DB_AND_ALL_OWN_ROOTS_REQUIRED')
    if set(live['file_states'].values()) != {'empty'}:
        code = 'FILE_ROOT_NOT_EMPTY_AFTER_READINESS' if phase == 'verify' else 'FRESH_EMPTY_ROOTS_REQUIRED'
        raise Blocked(code)


def empty_root_state(path, owner_uid):
    """Read at most one entry; never inspect a child, open its bytes or follow links."""
    import os
    import stat

    try:
        original = path.lstat()
    except FileNotFoundError:
        return 'absent'
    if not stat.S_ISDIR(original.st_mode) or original.st_uid != owner_uid:
        raise ValueError('UNSAFE_FILE_ROOT')
    if os.name != 'posix':  # offline Windows fixture; the remote collector is Linux-only
        with os.scandir(path) as entries:
            return 'nonempty' if next(entries, None) is not None else 'empty'
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        current = os.fstat(descriptor)
        if (current.st_dev, current.st_ino, current.st_uid) != (original.st_dev, original.st_ino, owner_uid):
            raise ValueError('FILE_ROOT_CHANGED')
        with os.scandir(descriptor) as entries:
            return 'nonempty' if next(entries, None) is not None else 'empty'
    finally:
        os.close(descriptor)


def collect_inventory(run, template, monotonic=None):
    """Full actual-ID scan, bounded by count, bytes, batch size and elapsed time."""
    import json
    import re
    import subprocess
    import time

    clock = monotonic or time.monotonic
    started = clock()
    total_bytes = 0

    def read(argv, byte_limit):
        nonlocal total_bytes
        remaining = 60 - (clock() - started)
        if remaining <= 0:
            raise Blocked('INVENTORY_RUNTIME_LIMIT')
        try:
            data = run(argv, timeout=min(15, remaining))
        except subprocess.TimeoutExpired:
            raise Blocked('INVENTORY_RUNTIME_LIMIT') from None
        if clock() - started >= 60:
            raise Blocked('INVENTORY_RUNTIME_LIMIT')
        total_bytes += len(data)
        if len(data) > byte_limit or total_bytes > 8 * 1024**2:
            raise Blocked('INVENTORY_BYTE_LIMIT')
        return data

    raw = read(['docker', 'ps', '-a', '-q', '--no-trunc'], 1024 * 65)
    try:
        identities = raw.decode('ascii').splitlines()
    except UnicodeDecodeError:
        raise Blocked('INVENTORY_IDS_INVALID') from None
    if not 1 <= len(identities) <= 1024 or len(set(identities)) != len(identities) or any(
            not re.fullmatch('[0-9a-f]{64}', identity) for identity in identities):
        raise Blocked('INVENTORY_IDS_INVALID')
    inventory, seen, projected_bytes, batches = [], set(), 0, 0
    for offset in range(0, len(identities), 64):
        requested = identities[offset:offset + 64]
        data = read(['docker', 'inspect', '--format', template, *requested], 1024**2)
        projected_bytes += len(data)
        batches += 1
        try:
            records = [json.loads(line) for line in data.decode('utf8').splitlines()]
            returned = [row['Id'] for row in records]
        except (UnicodeDecodeError, ValueError, TypeError, KeyError):
            raise Blocked('INVENTORY_PROJECTION_INVALID') from None
        if any(not isinstance(identity, str) or not re.fullmatch('[0-9a-f]{64}', identity) for identity in returned):
            raise Blocked('INVENTORY_PROJECTION_ID_MISMATCH')
        if len(returned) != len(requested) or len(set(returned)) != len(returned) or \
                set(returned) != set(requested) or seen.intersection(returned):
            raise Blocked('INVENTORY_PROJECTION_ID_MISMATCH')
        seen.update(returned)
        inventory.extend(records)
    if seen != set(identities):
        raise Blocked('INVENTORY_PROJECTION_ID_MISMATCH')
    elapsed = clock() - started
    if elapsed >= 60:
        raise Blocked('INVENTORY_RUNTIME_LIMIT')
    return inventory, {'count': len(inventory), 'id_bytes': len(raw), 'projection_bytes': projected_bytes,
                       'batches': batches, 'duration_seconds': elapsed}


def remote_probe():
    """Self-contained remote collector. PARAMS is supplied over the established SSH transport."""
    import datetime
    import hashlib
    import json
    import io
    import os
    import pathlib
    import re
    import socket
    import subprocess
    import tarfile

    p = PARAMS  # noqa: F821 -- injected before this function's source
    assert socket.gethostname() == 'aqyfzx10' and os.geteuid() == 1000

    def run(argv, data=None, timeout=40):
        result = subprocess.run(argv, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
        if result.returncode:
            raise RuntimeError('READ_ONLY_PROBE_COMMAND_FAILED')
        if len(result.stdout) > 8 * 1024**2:
            raise RuntimeError('BOUNDED_METADATA_LIMIT')
        return result.stdout

    def docker(name):
        return json.loads(run(['docker', 'inspect', name]))[0]

    def env(record):
        return dict(item.split('=', 1) for item in record['Config']['Env'] if '=' in item)

    def sql(db, query):
        assert re.fullmatch(r'[a-z][a-z0-9_]{0,62}', db)
        statement = "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL statement_timeout='8s';\n"
        statement += query + ';\nCOMMIT;'
        return json.loads(run(['docker', 'exec', '-i', p['pg'], 'sh', '-c',
                               'exec psql -X -qAt -U "$POSTGRES_USER" -d "$1" -v ON_ERROR_STOP=1',
                               'isolation-read', db], statement.encode()))

    def rows(table, predicate, columns='*'):
        assert re.fullmatch(r'[a-z_]+', table)
        return "COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)::text) FROM (SELECT " + \
            columns + ' FROM ' + table + ' WHERE ' + predicate + ") r),'[]'::jsonb)"

    components = {}
    for component in ['app', 'frontend', 'docreader']:
        record = docker('knowhub-asset-p0-' + component + '-' + p['old_sha'][:12])
        assert record['Config']['Labels']['knowhub.asset-application'] == p['old_sha']
        components[component] = record
    app = components['app']
    values = env(app)
    assert values['DB_NAME'] == p['old_db']
    assert values.get('DB_DRIVER', '') in ['', 'postgres', 'postgresql']
    assert values.get('FEISHU_SYNC_WORKER_ID', '') == ''
    assert values.get('FEISHU_SYNC_EXPECTED_WORKERS', '') == ''
    assert values.get('FEISHU_SYNC_SOURCE_SHA') == p['old_sha']
    assert values.get('FEISHU_SYNC_SAFETY_MODE', 'automatic') in ['', 'automatic']
    pg, redis = docker(p['pg']), docker(p['redis'])
    assert pg['State']['Running'] and redis['State']['Running']
    def endpoints(record):
        return {record['Name'].lstrip('/')} | {
            item for network in record['NetworkSettings']['Networks'].values()
            for item in [*(network.get('Aliases') or []), network.get('IPAddress', '')] if item}
    assert values['DB_HOST'] in endpoints(pg) and str(values['DB_PORT']) == '5432'
    redis_host, redis_port = values['REDIS_ADDR'].rsplit(':', 1)
    assert redis_host in endpoints(redis) and redis_port == '6379'
    parent = pathlib.Path(p['parent'])
    assert parent.resolve() == parent and parent.stat().st_uid == os.geteuid()
    if p.get('phase') != 'inspect':
        # Verify the ORIGINAL execution lease without opening it writable,
        # changing its PID receipt or pretending this reader owns the lease.
        lock = parent / '.resource-execution.lock'
        stat = lock.lstat()
        assert not lock.is_symlink() and stat.st_uid == os.geteuid()
        matching = []
        for line in pathlib.Path('/proc/locks').read_text().splitlines():
            fields = line.split()
            if len(fields) < 6 or fields[1] != 'FLOCK' or fields[3] != 'WRITE':
                continue
            major, minor, inode = fields[5].split(':')
            if (int(major, 16), int(minor, 16), int(inode)) == \
                    (os.major(stat.st_dev), os.minor(stat.st_dev), stat.st_ino):
                matching.append(int(fields[4]))
        assert matching == [p['lease_pid']] and (pathlib.Path('/proc') / str(p['lease_pid'])).stat().st_uid == 1000
    run_root = parent / ('asset-acceptance-' + p['run_id'])
    assert run_root.resolve() == run_root and not run_root.is_symlink()
    if run_root.exists():
        assert run_root.stat().st_uid == os.geteuid()
    file_roots, file_states = {}, {}
    for leaf in ['files', 'feishu-staging', 'docreader']:
        path = run_root / leaf
        assert parent in path.parents and path.resolve() == path and not path.is_symlink()
        state = empty_root_state(path, os.geteuid())
        file_roots[leaf], file_states[leaf] = str(path), state
    base = pathlib.PurePosixPath(values.get('LOCAL_STORAGE_BASE_DIR', ''))
    assert base.is_absolute() and values.get('STORAGE_TYPE', 'local') == 'local'
    file_mounts = [m for m in app['Mounts'] if base == pathlib.PurePosixPath(m['Destination'])]
    assert len(file_mounts) == 1 and file_mounts[0]['Type'] == 'bind'
    binds, config_files = {}, {}
    for component, record in components.items():
        binds[component] = {}
        for mount in record['Mounts']:
            destination = mount['Destination']
            leaf = {'/data/files': 'files', '/data/feishu-staging': 'feishu-staging',
                    '/tmp/docreader': 'docreader'}.get(destination)
            if leaf:
                assert mount['Type'] == 'bind' and pathlib.Path(mount['Source']).resolve() == pathlib.Path(mount['Source'])
                binds[component][destination] = {'old': mount['Source'], 'new': file_roots[leaf]}
            elif destination in ['/app/config/config.yaml', '/app/config/builtin_models.yaml']:
                source = pathlib.Path(mount['Source'])
                assert source.is_file() and not source.is_symlink() and source.resolve() == source
                config_files[destination] = hashlib.sha256(source.read_bytes()).hexdigest()
            else:
                # Unknown mounts cannot silently retain another source/cache path.
                raise RuntimeError('UNREVIEWED_MOUNT_DESTINATION')
    assert set(binds['app']) == {'/data/files', '/data/feishu-staging', '/tmp/docreader'}
    assert set(binds['docreader']) == {'/tmp/docreader'} and not binds['frontend']
    assert binds['app']['/tmp/docreader']['new'] == binds['docreader']['/tmp/docreader']['new']
    assert set(config_files) == {'/app/config/config.yaml', '/app/config/builtin_models.yaml'}

    def redis_read(command, number=0):
        assert command in ['DBSIZE', 'CLIENT LIST']
        auth = ''
        if values.get('REDIS_PASSWORD'):
            username = json.dumps(values['REDIS_USERNAME']) + ' ' if values.get('REDIS_USERNAME') else ''
            auth = 'AUTH ' + username + json.dumps(values['REDIS_PASSWORD']) + '\n'
        text = run(['docker', 'exec', '-i', p['redis'], 'redis-cli', '--raw'],
                   (auth + 'SELECT ' + str(number) + '\n' + command + '\n').encode()).decode()
        assert not any(word in text for word in ['NOAUTH', 'WRONGPASS', 'ERR '])
        return text.strip().splitlines()

    clients = {}
    for line in redis_read('CLIENT LIST'):
        if ' db=' in line:
            number = int(dict(part.split('=', 1) for part in line.split() if '=' in part)['db'])
            clients[str(number)] = clients.get(str(number), 0) + 1
    # Only endpoint selectors are returned for other existing containers, not
    # their complete ENV. Never inspect a guessed historical container name.
    tests = ' '.join('(eq (index (split . "=") 0) "' + key + '")' for key in p['endpoint_keys'])
    template = ('{"Id":{{json .Id}},"Name":{{json .Name}},"State":{"Running":{{json .State.Running}}},'
                '"HostConfig":{"ExtraHosts":{{json .HostConfig.ExtraHosts}},"NetworkMode":{{json .HostConfig.NetworkMode}}},'
                '"NetworkSettings":{"Networks":{{json .NetworkSettings.Networks}}},"Config":{"Env":['
                '{{range .Config.Env}}{{if or ' + tests + '}}{{json .}},{{end}}{{end}}null]}}')
    inventory, inventory_bounds = collect_inventory(run, template)
    consumers = classify_consumers(inventory, pg, redis, p['old_db'], p['new_db'], int(values.get('REDIS_DB') or '0'))
    configured, running = consumer_state(consumers, 'inspect', {}, '', p.get('new_redis_db'))
    sizes = {str(number): int(redis_read('DBSIZE', number)[-1]) for number in range(16)}
    candidates = [number for number in range(1, 15) if sizes[str(number)] == 0 and
                  number not in configured and str(number) not in clients]
    number = p.get('new_redis_db')
    if number is None:
        number = candidates[0] if candidates else None

    uid = p['user_id']
    token_predicate = "user_id='" + uid + "' AND md5(token)='" + p['token_md5'] + "'"
    selectors = {
        'tenants': ('id=10031', p['tenant_columns']),
        'users': ("id='" + uid + "'", p['user_columns']),
        'tenant_members': ("tenant_id=10031 AND user_id='" + uid + "' AND deleted_at IS NULL", '*'),
        'auth_tokens': (token_predicate, '*'),
        'models': ("deleted_at IS NULL AND status='active' AND (tenant_id=10031 OR "
                   "(tenant_id=10000 AND is_builtin))", p['model_columns']),
        'system_settings': ("key IN (" + ','.join("'" + key + "'" for key in p['settings']) + ')', p['setting_columns']),
        'source_id_sessions': ('id IN (SELECT session_id FROM auth_tokens WHERE ' + token_predicate + ')', '*'),
        'source_id_local_sessions': ('id IN (SELECT session_id FROM auth_tokens WHERE ' + token_predicate + ')', '*'),
        'external_identities': ("user_id='" + uid + "' AND issuer IN (SELECT issuer FROM source_id_sessions "
                                'WHERE id IN (SELECT session_id FROM auth_tokens WHERE ' + token_predicate + '))', '*'),
    }
    metadata = "jsonb_build_object('version',(SELECT to_jsonb(s) FROM schema_migrations s)," + \
        "'columns',(SELECT jsonb_agg(jsonb_build_array(table_name,column_name,data_type,udt_name," + \
        "is_nullable,column_default) ORDER BY table_name,ordinal_position) FROM information_schema.columns " + \
        "WHERE table_schema='public'),'constraints',(SELECT jsonb_agg(jsonb_build_array(c.relname," + \
        "x.conname,pg_get_constraintdef(x.oid)) ORDER BY c.relname,x.conname) FROM pg_constraint x " + \
        "JOIN pg_class c ON c.oid=x.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public')," + \
        "'indexes',(SELECT jsonb_agg(jsonb_build_array(tablename,indexname,indexdef) ORDER BY tablename,indexname) " + \
        "FROM pg_indexes WHERE schemaname='public'),'triggers',(SELECT jsonb_agg(jsonb_build_array(c.relname," + \
        "t.tgname,t.tgenabled,pg_get_triggerdef(t.oid)) ORDER BY c.relname,t.tgname) FROM pg_trigger t " + \
        "JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace " + \
        "WHERE n.nspname='public' AND NOT t.tgisinternal),'functions',(SELECT jsonb_agg(pg_get_functiondef(f.oid) " + \
        "ORDER BY f.proname,pg_get_function_identity_arguments(f.oid)) FROM pg_proc f JOIN pg_namespace n " + \
        "ON n.oid=f.pronamespace WHERE n.nspname='public' AND f.prokind IN ('f','p')),'extensions'," + \
        "(SELECT jsonb_agg(jsonb_build_array(extname,extversion) ORDER BY extname) FROM pg_extension))"

    def database(name, count_empty=False):
        pairs = ["'schema'," + metadata]
        pairs.append("'database_identity',(SELECT jsonb_build_object('name',datname,'oid',oid::text,"
                     "'xmin',xmin::text,'owner',pg_get_userbyid(datdba)) FROM pg_database "
                     "WHERE datname=current_database())")
        pairs.append("'database_info',(SELECT jsonb_build_object('name',datname,'owner',pg_get_userbyid(datdba),"
                     "'encoding',pg_encoding_to_char(encoding),'collation',datcollate,'ctype',datctype,"
                     "'acl',datacl::text,'allow_connections',datallowconn,'connection_limit',datconnlimit) "
                     "FROM pg_database WHERE datname=current_database())")
        for table, (predicate, columns) in selectors.items():
            pairs.append("'" + table + "'," + rows(table, predicate, columns))
        pairs.append("'server_now',to_jsonb(now())")
        if count_empty:
            pairs.append("'migration_seeds',jsonb_build_object(" + ','.join(
                "'" + table + "'," + rows(table, 'TRUE') for table in p['seed_tables']) + ')')
            pairs.append("'fresh_rollout'," + rows('system_settings',
                         "key='usage.analytics.mcp_server_collecting_since'", p['setting_columns']))
            pairs.append("'startup_usage_marker'," + rows('system_settings',
                         "key='usage.analytics.collecting_since'", 'id,' + p['setting_columns']))
            pairs.append("'tenant_storage_binding',(SELECT to_jsonb(t) FROM "
                         "(SELECT id,storage_used,default_storage_backend_id FROM tenants WHERE id=10031) t)")
            tables = sql(name, "SELECT COALESCE(jsonb_agg(table_name ORDER BY table_name),'[]'::jsonb) "
                         "FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'")
            assert 1 <= len(tables) <= 512 and all(re.fullmatch(r'[a-z_][a-z0-9_]*', table) for table in tables)
            counts = ' UNION ALL '.join("SELECT '" + table + "' AS name,count(*) AS n FROM \"" + table + '\"'
                                        for table in tables)
            pairs.append("'all_table_counts',(SELECT jsonb_object_agg(name,n) FROM (" + counts + ') counted)')
            pairs.append("'fresh_storage_backends'," + rows('storage_backends', 'TRUE'))
            pairs.append("'empty_counts',jsonb_build_object(" + ','.join(
                "'" + table + "',(SELECT count(*) FROM " + table + ')' for table in p['empty_tables']) + ')')
            # Catch accidental non-whitelisted identity/config rows too.
            pairs.append("'bootstrap_counts',jsonb_build_object(" + ','.join(
                "'" + table + "',(SELECT count(*) FROM " + table + ')' for table in selectors) + ')')
            pairs.append("'extra_setting_keys',COALESCE((SELECT jsonb_agg(key ORDER BY key) FROM system_settings "
                         "WHERE key NOT IN (" + ','.join("'" + key + "'" for key in p['settings']) + ")),'[]'::jsonb)")
        result = sql(name, 'SELECT jsonb_build_object(' + ','.join(pairs) + ')')
        if count_empty:
            result['vendor'] = vendor_snapshot(sql, name)
        return result

    vendor_artifacts = []
    for artifact in VENDOR_ARTIFACTS:
        path = artifact['path']
        sha = run(['docker', 'exec', p['pg'], 'sha256sum', path]).decode().split()[0]
        size = int(run(['docker', 'exec', p['pg'], 'stat', '-L', '-c', '%s', path]).decode().strip())
        vendor_artifacts.append({'path': path, 'size': size, 'sha256': sha})

    old = database(p['old_db'])
    exists = sql('postgres', "SELECT to_jsonb(EXISTS(SELECT 1 FROM pg_database WHERE datname='" + p['new_db'] + "'))")
    new = database(p['new_db'], True) if exists else None
    stage = parent / ('asset-unified-' + p['target_sha'][:12] + p['stage_suffix'])
    staged = None
    if (stage / 'result.json').is_file() and json.loads((stage / 'result.json').read_text()).get('status') == 'PASS':
        assert stage.resolve() == stage and stage.stat().st_uid == os.geteuid()
        result = json.loads((stage / 'result.json').read_text())
        assert result['status'] == 'PASS' and result['source_sha'] == p['target_sha']
        assert set(result['images']) == {'app', 'frontend', 'docreader'}
        for item in result['images'].values():
            image = json.loads(run(['docker', 'image', 'inspect', item['id']]))[0]
            assert image['Config']['Labels']['org.opencontainers.image.revision'] == p['target_sha']
        binary = stage / 'image-app' / 'WeKnora'
        migrations = stage / 'image-app' / 'migrations' / 'versioned'
        assert binary.is_file() and migrations.is_dir()
        assert binary.resolve() == binary and migrations.resolve() == migrations
        assert all(not file.is_symlink() for file in migrations.glob('*.up.sql'))
        staged = {'images': result['images'], 'binary_sha256': hashlib.sha256(binary.read_bytes()).hexdigest(),
                  'source_migrations_lf_sha256': {f.name: hashlib.sha256(f.read_bytes().replace(b'\r\n', b'\n')).hexdigest()
                                                  for f in sorted(migrations.glob('*.up.sql'))},
                  'migrations': {f.name: hashlib.sha256(f.read_bytes()).hexdigest()
                                 for f in sorted(migrations.glob('*.up.sql'))}, 'stage': str(stage)}
    installed_migrations = {}
    # docker cp to stdout is a READ, also valid after the old APP is stopped.
    archive = run(['docker', 'cp', app['Id'] + ':/app/migrations/versioned', '-'])
    with tarfile.open(fileobj=io.BytesIO(archive), mode='r|*') as source:
        for member in source:
            if member.isfile() and member.name.endswith('.up.sql'):
                installed_migrations[pathlib.PurePosixPath(member.name).name] = \
                    hashlib.sha256(source.extractfile(member).read()).hexdigest()
    migration_tools = run(['docker', 'exec', app['Id'], 'sh', '-c',
                           'for p in /app/schema-upgrade /app/migrate /usr/local/bin/migrate; '
                           'do if test -x "$p"; then printf "%s\\n" "$p"; fi; done']).decode().splitlines() \
        if app['State']['Running'] else []
    migrate = None
    if '/usr/local/bin/migrate' in migration_tools:
        tool = subprocess.run(['docker', 'exec', app['Id'], '/usr/local/bin/migrate', '-version'],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15)
        version = (tool.stdout + tool.stderr).decode().strip()
        assert tool.returncode == 0 and re.fullmatch(r'[vV0-9.\-+a-zA-Z ()]+', version)
        tool_hash = run(['docker', 'exec', app['Id'], 'sha256sum', '/usr/local/bin/migrate']).decode().split()[0]
        migrate = {'path': '/usr/local/bin/migrate', 'version': version, 'sha256': tool_hash}
    namespaces = {key: value for key, value in values.items() if any(
        word in key.upper() for word in ['DSN', 'DATABASE_URL', 'PGVECTOR', 'NEO4J', 'MILVUS', 'QDRANT',
                                         'ELASTIC', 'OPENSEARCH', 'VECTORSTORE', 'RETRIEVE', 'STORAGE_TYPE'])}
    guard = {'__name__': 'isolation_readonly_resource_guard'}
    exec(p['resource_guard'], guard)
    resources = guard['read_snapshot']()
    resource_admission = None
    if p.get('phase') != 'inspect':
        resource_admission = guard['require_admission']('start', 8 * 1024**3, 10 * 1024**3)
    target_names = {key: 'knowhub-isolated-' + key + '-' + p['run_id'][:12]
                    for key in ['app', 'frontend', 'docreader']}
    target = {}
    # Exact names only; absence is recorded without creating a container.
    all_names = {record['Name'].lstrip('/') for record in inventory}
    for key, name in target_names.items():
        if name in all_names:
            target[key] = docker(name)
    target_network_records = {}
    for name in sorted({name for record in target.values() for name in record['NetworkSettings']['Networks']}):
        if not re.fullmatch('[A-Za-z0-9][A-Za-z0-9_.-]{0,127}', name):
            raise Blocked('TARGET_NETWORK_NAME_INVALID')
        records = json.loads(run(['docker', 'network', 'inspect', name]))
        if len(records) != 1 or records[0].get('Name') != name or not re.fullmatch(
                '[0-9a-f]{64}', records[0].get('Id', '')) or records[0]['Id'] in {
                    record['Id'] for record in target_network_records.values()}:
            raise Blocked('TARGET_NETWORK_INSPECT_IDENTITY_MISMATCH')
        target_network_records[name] = {'Name': name, 'Id': records[0]['Id']}
    incident_app = None
    if p.get('incident_app_id'):
        if p['phase'] not in ['attest-mount-repair', 'authorize-app2-start', 'verify-authorized-app2'] or p['incident_app_id'] != \
                '6b1403bddacbee2a0b9442bf0a5bb91831611942127e273db4cfcba982c761bd':
            raise Blocked('EXACT_CREATE_ONLY_INCIDENT_SCOPE_REQUIRED')
        incident_app = docker(p['incident_app_id'])
    target_binary = None
    if target.get('app', {}).get('State', {}).get('Running'):
        target_binary = target_executable_digest(run, target['app'])
    preparation_migration = None
    if p.get('migration_container_id'):
        import urllib.parse
        record = docker(p['migration_container_id'])
        arguments = (record['Config'].get('Entrypoint') or []) + (record['Config'].get('Cmd') or [])
        if '-database' not in arguments or len(arguments) <= arguments.index('-database') + 1:
            raise Blocked('ORIGINAL_MIGRATION_DATABASE_ARGUMENT_REQUIRED')
        parsed = urllib.parse.urlsplit(arguments[arguments.index('-database') + 1])
        if parsed.scheme not in ['postgres', 'postgresql'] or parsed.path != '/' + p['new_db'] or \
                arguments[-1] != 'up':
            raise Blocked('ORIGINAL_MIGRATION_TARGET_OR_DIRECTION_MISMATCH')
        preparation_migration = {'id': record['Id'], 'image': record['Image'],
                                 'exit_code': record['State']['ExitCode'], 'running': record['State']['Running'],
                                 'finished_utc': record['State']['FinishedAt'],
                                 'database': parsed.path[1:], 'direction': arguments[-1]}

    readiness = None
    if p['phase'] in ['verify', 'verify-authorized-app2']:
        import urllib.request
        if set(target) != {'app', 'frontend', 'docreader'}:
            raise Blocked('EXACT_THREE_TARGET_COMPONENTS_REQUIRED')
        for record in target.values():
            target_ready(record)
        if staged is None:
            raise Blocked('VALIDATED_TARGET_IMAGES_NOT_STAGED')
        assert target['app']['Image'] == staged['images']['app']['id'] and target_binary == staged['binary_sha256']
        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                return None
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        origin = p['readiness_origin']
        with opener.open(origin + '/health', timeout=5) as response:
            assert response.status == 200
        if old['source_id_local_sessions'] or len(old['auth_tokens']) != 1:
            raise Blocked('READINESS_REQUIRES_SUPPORTED_CURRENT_SESSION')
        access = old['auth_tokens'][0]
        if access['is_revoked'] or access['token_type'] != 'access_token' or parse_timestamp(
                access['expires_at']) <= parse_timestamp(old['server_now']):
            raise Blocked('READINESS_CURRENT_ACCESS_DENIED')
        token = access['token']
        request = urllib.request.Request(origin + '/api/v1/system/info', headers={'Authorization': 'Bearer ' + token})
        with opener.open(request, timeout=5) as response:
            assert response.status == 200
            content = response.read(65537)
            assert len(content) <= 65536
        info = json.loads(content)
        info = info.get('data', info)
        readiness = {'health_status': 200, 'info_status': 200,
                     'commit_id': info.get('commit_id'), 'db_version': str(info.get('db_version'))}
        # No persistent startup files are source-supported. Sample AFTER
        # readiness; a transient write-check remains a rejected observation.
        for leaf, value in file_roots.items():
            path = pathlib.Path(value)
            assert path.resolve() == path and not path.is_symlink() and path.stat().st_uid == os.geteuid()
            file_states[leaf] = empty_root_state(path, os.geteuid())
    output = {'observed_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
              'components': components, 'postgres': {'id': pg['Id'], 'image': pg['Image']},
              'vendor_artifacts': vendor_artifacts,
              'redis': {'id': redis['Id'], 'image': redis['Image'], 'sizes': sizes, 'clients': clients,
                        'configured_dbs': sorted(configured), 'consumers': consumers,
                        'candidates': candidates, 'selected': number},
              'running_old_apps': running, 'new_db_exists': exists, 'old': old, 'new': new,
              'file_roots': file_roots, 'file_states': file_states, 'bind_deltas': binds,
              'config_file_sha256': config_files,
              'stage': staged, 'target_names': target_names, 'target': target,
              'target_network_records': target_network_records,
              'target_binary_sha256': target_binary,
              'inventory_bounds': inventory_bounds,
              'http_readiness': readiness, 'preparation_migration': preparation_migration,
              'incident_app': incident_app, 'resource_admission': resource_admission,
              'execution_lease_pid': p.get('lease_pid'),
              'installed_migrations': installed_migrations, 'migration_tools': migration_tools, 'migrate': migrate,
              'namespace_config': namespaces, 'resources': resources,
              'mysql_pid': run(['systemctl', 'show', 'mysql.service', '--property=MainPID', '--value']).decode().strip()}
    print(json.dumps(output))


def auth_checks(snapshot):
    """Validate current persisted identity/expiry without minting or refreshing a session."""
    data = snapshot['old']
    if any(len(data[key]) != 1 for key in ['tenants', 'users', 'tenant_members', 'auth_tokens']):
        raise Blocked('EXACT_IDENTITY_ROWS_REQUIRED')
    user, member, token = (data[key][0] for key in ['users', 'tenant_members', 'auth_tokens'])
    if (not user['is_active'] or user['deleted_at'] or member['status'] != 'active' or
            member['role'] not in ['owner', 'admin', 'contributor'] or user['tenant_id'] != TENANT or
            data['tenants'][0]['status'] != 'active' or data['tenants'][0]['deleted_at'] or
            token['is_revoked'] or token['token_type'] != 'access_token'):
        raise Blocked('CURRENT_AUTHORITY_DENIED')
    now = parse_timestamp(data['server_now'])
    if parse_timestamp(token['expires_at']) <= now:
        raise Blocked('CURRENT_TOKEN_EXPIRED_REINSPECT_AFTER_NORMAL_LOGIN')
    if data['source_id_local_sessions']:
        raise Blocked('LOCAL_SID_POLICY_CLOSURE_REQUIRES_EXACT_REVIEW_NO_SESSION_SHORTCUT')
    if token['session_id']:
        if len(data['source_id_sessions']) != 1 or len(data['external_identities']) != 1:
            raise Blocked('EXACT_EXTERNAL_IDENTITY_REQUIRED')
        session = data['source_id_sessions'][0]
        if session['revoked'] or not session['session_index_hash'] or \
                parse_timestamp(session['expires_at']) <= now:
            raise Blocked('CURRENT_EXTERNAL_SESSION_DENIED')
    if not data['models'] or len(data['models']) > 64:
        raise Blocked('BOUNDED_APPROVED_MODEL_SET_REQUIRED')
    ids = {model['id'] for model in data['models']}
    choices = [row['value'] for row in data['system_settings'] if row['key'].startswith('model.default.')]
    choices += list((data['tenants'][0].get('default_settings') or {}).values())
    if any(value and value not in ids for value in choices):
        raise Blocked('DEFAULT_MODEL_NOT_IN_CURRENT_APPROVED_SET')
    if not any(row['key'] == 'integration.feishu.personal_app' for row in data['system_settings']):
        raise Blocked('ENTERPRISE_FEISHU_APP_CONFIG_MISSING')
    config = snapshot['namespace_config']
    if set(config.get('RETRIEVE_DRIVER', '').split(',')) != {'postgres'} or \
            config.get('NEO4J_ENABLE', '').lower() == 'true' or any(
                value for key, value in config.items() if any(word in key.upper()
                for word in ['DSN', 'DATABASE_URL', 'PGVECTOR'])):
        raise Blocked('INDEPENDENT_STORE_NAMESPACE_REQUIRES_EXACT_ROOT_REVIEW')
    if data['tenants'][0]['retriever_engines'] not in [{'engines': []}, []]:
        raise Blocked('TENANT_RETRIEVER_OVERRIDE_REQUIRES_CURRENT_STORE_REVIEW')
    return {key: data[key] for key in ['tenants', 'users', 'tenant_members', 'auth_tokens', 'models',
                                      'system_settings', 'source_id_sessions', 'external_identities']}


def check_params(params, args, host):
    """Do not turn a caller-supplied manifest into an arbitrary SQL/host collector."""
    fixed = {'old_db': OLD_DB, 'pg': PG, 'redis': REDIS, 'parent': host.PARENT, 'settings': SETTING_KEYS,
             'tenant_columns': TENANT_COLUMNS, 'user_columns': USER_COLUMNS,
             'setting_columns': SETTING_COLUMNS, 'model_columns': MODEL_COLUMNS, 'empty_tables': EMPTY_TABLES,
             'old_sha': args.source_sha, 'target_sha': args.target_sha, 'resource_guard': host.resource_guard_source(),
             'endpoint_keys': ENDPOINT_KEYS, 'seed_tables': list(SEED_ROWS), 'readiness_origin': READINESS_ORIGIN}
    if any(params.get(key) != value for key, value in fixed.items()):
        raise Blocked('MANIFEST_FIXED_SCOPE_OR_COLLECTOR_DRIFT')
    if not re.fullmatch('[0-9a-f]{32}', params.get('run_id', '')) or \
            params.get('new_db') != 'asset_acceptance_' + params['run_id'] or \
            not re.fullmatch('[0-9a-f]{32}', params.get('token_md5', '')):
        raise Blocked('MANIFEST_NAMESPACE_OR_IDENTITY_SELECTOR_INVALID')
    if str(uuid.UUID(params['user_id'])) != params['user_id'] or params.get('new_redis_db') not in range(1, 15):
        raise Blocked('MANIFEST_USER_OR_REDIS_SCOPE_INVALID')
    expected_suffix = '' if args.stage_attempt == '1' else '-attempt-' + args.stage_attempt
    if params.get('stage_suffix') != expected_suffix:
        raise Blocked('MANIFEST_STAGE_ATTEMPT_MISMATCH')


def validate(phase, sealed, live):
    baseline = sealed['inventory']
    if live['postgres'] != baseline['postgres'] or live['redis']['id'] != baseline['redis']['id'] or \
            live['redis']['image'] != baseline['redis']['image'] or live['mysql_pid'] != '1518':
        raise Blocked('SHARED_CONTAINER_OR_MYSQL_IDENTITY_DRIFT')
    current = auth_checks(live)
    if digest(current) != sealed['whitelist_sha256']:
        raise Blocked('SOURCE_WHITELIST_OR_AUTHORITY_DRIFT_REINSPECT')
    def stage_identity(stage):
        return {key: value for key, value in (stage or {}).items() if key != 'source_migrations_lf_sha256'}
    if live['old']['schema'] != baseline['old']['schema'] or \
            stage_identity(live['stage']) != stage_identity(baseline['stage']):
        raise Blocked('SOURCE_SCHEMA_OR_STAGED_IMAGE_DRIFT')
    if live['old']['database_info'] != baseline['old']['database_info']:
        raise Blocked('ORIGINAL_DATABASE_OWNER_LOCALE_OR_ACCESS_DRIFT')
    if live['config_file_sha256'] != baseline['config_file_sha256'] or live['bind_deltas'] != baseline['bind_deltas']:
        raise Blocked('CONFIG_BYTES_OR_FILE_BIND_PLAN_DRIFT')
    if not live['stage']:
        raise Blocked('VALIDATED_TARGET_IMAGES_NOT_STAGED')
    if digest(live['stage'].get('source_migrations_lf_sha256')) != SOURCE_CHAIN_LF_SHA256:
        raise Blocked('SOURCE_ATTESTED_MIGRATION_CHAIN_REQUIRED')
    if live['stage']['migrations'] != live['installed_migrations']:
        raise Blocked('TARGET_MIGRATION_CHAIN_DIFF_REQUIRES_NEW_SCHEMA_REVIEW')
    issued = sealed.get('reinspection', {}).get('validated_at', baseline['old']['server_now'])
    elapsed = (parse_timestamp(live['old']['server_now']) - parse_timestamp(issued)).total_seconds()
    authorized_phase = phase in ['authorize-app2-start', 'verify-authorized-app2']
    authorized_running = phase == 'verify-authorized-app2'
    if authorized_phase:
        validate_app2_clearance(sealed.get('app2_clearance'), live)
    elif sealed.get('app2_clearance'):
        raise Blocked('CLEARANCE_NOT_VALID_FOR_LEGACY_PHASE')
    repair = phase == 'attest-mount-repair' or authorized_phase
    incident = validate_mount_incident_current(sealed, live) if repair else None
    post_start = phase == 'verify' or repair
    if elapsed < 0 or phase not in ['reinspect-prepared', 'attest-mount-repair', 'authorize-app2-start', 'verify-authorized-app2'] and elapsed > 3600:
        raise Blocked('MANIFEST_EXPIRED_REINSPECT')
    old = live['components']
    for key, original in baseline['components'].items():
        if old[key]['Id'] != original['Id'] or old[key]['Image'] != original['Image'] or \
                old[key]['Config'] != original['Config'] or sorted(old[key]['Mounts'], key=lambda m: m['Destination']) != \
                sorted(original['Mounts'], key=lambda m: m['Destination']):
            raise Blocked('ORIGINAL_RUNTIME_CONFIG_OR_MOUNT_DRIFT')
        expected_host = dict(original['HostConfig'])
        if phase in ['validate-cutover', 'verify', 'attest-mount-repair', 'authorize-app2-start', 'verify-authorized-app2']:
            expected_host['RestartPolicy'] = {'Name': 'no', 'MaximumRetryCount': 0}
        if old[key]['HostConfig'] != expected_host:
            raise Blocked('ORIGINAL_HOST_SETTINGS_DRIFT')
    number = sealed['params']['new_redis_db']
    consumers = live['redis']['consumers']
    if repair:
        consumers = [row for row in consumers if row['id'] != MOUNT_INCIDENT_APP1]
    configured, running = consumer_state(consumers, 'verify' if repair else phase, live['target'].get('app', {}),
                                         live['target_names']['app'], number)
    if number in [None, 0, 15] or number in configured:
        raise Blocked('REDIS_CONFIGURED_CONSUMER_COLLISION')
    if not post_start and (live['redis']['sizes'][str(number)] or str(number) in live['redis']['clients']):
        raise Blocked('REDIS_NOT_UNUSED')
    validate_file_policy(live, phase)
    new = live['new']
    if sealed.get('preparation_link'):
        validate_prepared_lineage(sealed['preparation_link'], live)
    if sealed.get('prepared_identity') and new['database_identity'] != sealed['prepared_identity']:
        raise Blocked('ATTESTED_PREPARED_DATABASE_IDENTITY_DRIFT')
    if new['database_info'] != {**baseline['old']['database_info'], 'name': sealed['params']['new_db']}:
        raise Blocked('FRESH_DATABASE_OWNER_LOCALE_OR_ACCESS_MISMATCH')
    vendor_counts = validate_vendor_proof(sealed.get('vendor_proof'), live)
    verify_schema_forms(baseline['old']['schema'], new['schema'])
    if new['schema']['version'] != {'version': 3072, 'dirty': False}:
        raise Blocked('SCHEMA_3072_CLEAN_REQUIRED')
    if any(new['empty_counts'].values()):
        raise Blocked('FRESH_DATABASE_CONTAINS_BUSINESS_SOURCE_TASK_OR_PRIVATE_OAUTH_ROWS')
    validate_seeds(new, baseline['old']['server_now'])
    allowed_tables = set(current) | {'schema_migrations', 'storage_backends'} | set(SEED_ROWS)
    if new['all_table_counts'].get('schema_migrations') != 1 or any(
            count for table, count in new['all_table_counts'].items() if table not in allowed_tables and
            (table not in vendor_counts or count != vendor_counts[table])):
        raise Blocked('NON_WHITELISTED_TABLE_ROWS_IN_FRESH_DATABASE')
    extras = set(new['extra_setting_keys'])
    rollout_key = 'usage.analytics.mcp_server_collecting_since'
    marker_target = {'app': incident['app1']} if repair else live['target']
    validate_startup_usage_marker('verify' if repair else phase, new, marker_target)
    if not post_start and extras != {rollout_key}:
        raise Blocked('UNEXPECTED_FRESH_SETTINGS_OR_IMPORTED_CONTROL_ROWS')
    if post_start and any(key not in {rollout_key, 'usage.analytics.collecting_since'} and not key.startswith(
            'integration.feishu.automatic_service_v1') for key in extras):
        raise Blocked('UNEXPECTED_POST_START_CONFIGURATION_ROWS')
    for table, expected in current.items():
        if phase == 'reinspect-prepared':
            expected = []
        expected_count = len(expected) + (len(extras) if table == 'system_settings' else 0)
        matches = new[table] == expected
        if table == 'models' and post_start and not matches:
            matches = verify_builtin_api_key_reseal('verify', expected, new[table], sealed, live)
        if not matches or new['bootstrap_counts'][table] != expected_count:
            raise Blocked('EXACT_DESTINATION_WHITELIST_MISMATCH_' + table.upper())
    backends = new['fresh_storage_backends']
    if not post_start and backends:
        raise Blocked('NO_HISTORICAL_STORAGE_BACKEND_COPY_ALLOWED')
    if post_start:
        prefix = dict(item.split('=', 1) for item in baseline['components']['app']['Config']['Env']
                      if '=' in item).get('LOCAL_STORAGE_PATH_PREFIX', '').strip()
        expected_config = {'path_prefix': prefix} if prefix else {}
        if len(backends) != 1 or any(backends[0].get(key) != value for key, value in {
                'tenant_id': 10031, 'provider': 'local', 'source': 'env', 'status': 'active',
                'legacy_alias': True, 'deleted_at': None, 'config': expected_config}.items()):
            raise Blocked('FRESH_ENV_LOCAL_BACKEND_IDENTITY_MISMATCH')
        binding = new['tenant_storage_binding']
        if not binding or binding['default_storage_backend_id'] != backends[0]['id'] or binding['storage_used'] != 0:
            raise Blocked('FRESH_TENANT_STORAGE_BINDING_MISMATCH')
    if new['bootstrap_counts']['source_id_local_sessions']:
        raise Blocked('UNREVIEWED_LOCAL_SESSION_ROWS')
    if phase in ['validate-prepare', 'reinspect-prepared']:
        if live['target'] or running != [old['app']['Id']]:
            raise Blocked('PREPARE_REQUIRES_ORIGINAL_SOLE_APP_AND_NO_TARGET_CONTAINERS')
        return
    if any(record['State']['Running'] for record in old.values()) or running:
        raise Blocked('OLD_COMPONENTS_MUST_BE_STOPPED')
    if any(record['HostConfig']['RestartPolicy']['Name'] != 'no' for record in old.values()):
        raise Blocked('OLD_COMPONENTS_MUST_NOT_AUTOMATICALLY_RESTART')
    if phase == 'validate-cutover':
        if live['target']:
            raise Blocked('UNKNOWN_PARTIAL_TARGET_CONTAINERS_NO_AUTOMATIC_RESUME')
        return
    if authorized_running:
        if set(live['target']) != {'app', 'frontend', 'docreader'} or \
                live['target_binary_sha256'] != '7c015ccee0d664504e0e466781687bca6d6cee2a75aa0163711f38bff20fb30b' or \
                live['target_binary_sha256'] != live['stage']['binary_sha256'] or \
                live['http_readiness'] != {'health_status': 200, 'info_status': 200,
                                          'commit_id': sealed['params']['target_sha'], 'db_version': '3072'}:
            raise Blocked('AUTHORIZED_APP2_RUNNING_PROOF_REQUIRED')
    if repair:
        if not {'frontend', 'docreader'} <= set(live['target']) <= {'app', 'frontend', 'docreader'}:
            raise Blocked('EXACT_RETAINED_PEERS_REQUIRED')
        for component in ['frontend', 'docreader']:
            target_ready(live['target'][component])
    else:
        if set(live['target']) != {'app', 'frontend', 'docreader'}:
            raise Blocked('EXACT_THREE_TARGET_COMPONENTS_REQUIRED')
        if live['target_binary_sha256'] != live['stage']['binary_sha256']:
            raise Blocked('TARGET_RUNNING_PROCESS_BINARY_MISMATCH')
        if live['http_readiness'] != {'health_status': 200, 'info_status': 200,
                                      'commit_id': sealed['params']['target_sha'], 'db_version': '3072'}:
            raise Blocked('TARGET_HTTP_SOURCE_SCHEMA_READINESS_MISMATCH')
    for component, target in live['target'].items():
        if repair and component == 'app' and target['Id'] == MOUNT_INCIDENT_APP1:
            continue  # Already checked as contained UNSAFE evidence, never a verified runtime.
        if not (repair and component == 'app' and not authorized_running):
            target_ready(target)
        prior = baseline['components'][component]
        expected = dict(prior['Config'])
        expected.pop('Hostname', None)
        actual = dict(target['Config'])
        actual.pop('Hostname', None)
        expected['Image'] = actual.get('Image')  # actual immutable image ID is checked separately below
        expected['Labels'] = {**expected.get('Labels', {}),
                              'knowhub.asset-application': sealed['params']['target_sha'],
                              'org.opencontainers.image.revision': sealed['params']['target_sha']}
        values = dict(item.split('=', 1) for item in expected['Env'] if '=' in item)
        values['KNOWHUB_SOURCE_SHA'] = sealed['params']['target_sha']
        if component == 'app':
            values.update(DB_NAME=sealed['params']['new_db'], REDIS_DB=str(number),
                          FEISHU_SYNC_SOURCE_SHA=sealed['params']['target_sha'])
        if component == 'frontend':
            values['APP_HOST'] = live['target_names']['app']
        expected['Env'] = sorted(key + '=' + value for key, value in values.items())
        actual['Env'] = sorted(actual['Env'])
        if actual != expected or target['Image'] != live['stage']['images'][component]['id']:
            raise Blocked('TARGET_PINNED_RUNTIME_OR_EXACT_CONFIG_DELTA_MISMATCH')
        changes = baseline['bind_deltas'][component]
        if repair and component == 'app' and not authorized_running:
            pre_start_mount_gate(prior, target, changes, expected, live['stage']['images'][component]['id'],
                                 live['target_names'][component], create_only=True,
                                 network_records={name: live.get('target_network_records', {}).get(name)
                                                  for name in target['NetworkSettings']['Networks']})
            continue  # Created-only gate checked aliases and independently attested empty IDs.
        else:
            verify_isolation_mounts(prior, target, changes, create_only=authorized_running and component == 'app')
        if set(target['NetworkSettings']['Networks']) != set(prior['NetworkSettings']['Networks']):
            raise Blocked('TARGET_NETWORK_IDENTITY_DRIFT')
        for network, attached in target['NetworkSettings']['Networks'].items():
            original = prior['NetworkSettings']['Networks'][network]
            def aliases(entry):
                return {value for value in entry.get('Aliases') or [] if not re.fullmatch('[0-9a-f]{12,64}', value)}
            if aliases(attached) != aliases(original) | {live['target_names'][component]} or \
                    attached['NetworkID'] != original['NetworkID']:
                raise Blocked('TARGET_ROUTING_ALIAS_DRIFT')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase', choices=PHASES)
    parser.add_argument('--source-sha', required=True, help='exact original running source SHA')
    parser.add_argument('--target-sha', required=True, help='exact validated staged target source SHA')
    parser.add_argument('--stage-attempt', default='1')
    parser.add_argument('--output-dir', type=Path, required=True, help='existing private directory outside repository')
    parser.add_argument('--manifest', type=Path)
    parser.add_argument('--manifest-sha256')
    parser.add_argument('--vendor-proof', type=Path)
    parser.add_argument('--vendor-proof-sha256')
    parser.add_argument('--preparation-evidence', type=Path)
    parser.add_argument('--preparation-evidence-sha256')
    parser.add_argument('--start-clearance', type=Path)
    parser.add_argument('--start-clearance-sha256')
    parser.add_argument('--incident-evidence', type=Path)
    parser.add_argument('--incident-evidence-sha256')
    parser.add_argument('--lease-pid', type=int, help='actual root lease-holding process PID; validators check /proc/locks')
    args = parser.parse_args()
    for sha in [args.source_sha, args.target_sha]:
        if not re.fullmatch('[0-9a-f]{40}', sha):
            parser.error('exact lowercase full source SHAs required')
    if not re.fullmatch('[1-9][0-9]{0,2}', args.stage_attempt):
        parser.error('bounded numeric staging attempt required')
    root = Path(__file__).resolve().parents[2]
    ancestry = subprocess.run(['git', 'merge-base', '--is-ancestor', args.source_sha, args.target_sha],
                              cwd=root, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if ancestry.returncode:
        parser.error('target must be a known descendant of the protected original source; no older binary rollback')
    output = args.output_dir.resolve(strict=True)
    if not output.is_dir() or output == root or root in output.parents:
        parser.error('output must be an existing outside-repository directory')
    receipt = {'phase': args.phase, 'status': 'NOT_RUN', 'model': 'UNKNOWN',
               'source_sha': args.source_sha, 'target_sha': args.target_sha,
               'scope': 'read-only phase validation; no initialization/cutover/acceptance approval'}
    # Import only at runtime. AST/compile checks require no DPAPI/SSH or third-party imports.
    import knowledge_asset_acceptance as acceptance
    import upstream_v091_test_host as host

    sealed = None
    live = None
    incident_context = None
    start_clearance = None
    try:
        if args.phase != 'inspect':
            if not args.manifest or not re.fullmatch('[0-9a-f]{64}', args.manifest_sha256 or ''):
                raise Blocked('SEALED_MANIFEST_AND_EXPECTED_DIGEST_REQUIRED')
            sealed = json.loads(acceptance.crypto.crypt(args.manifest.read_bytes(), False))
            if digest(sealed) != args.manifest_sha256 or sealed['params']['old_sha'] != args.source_sha or \
                    sealed['params']['target_sha'] != args.target_sha:
                raise Blocked('MANIFEST_DIGEST_OR_SOURCE_PIN_MISMATCH')
            if args.vendor_proof:
                proof = read_pinned_json(args.vendor_proof, args.vendor_proof_sha256)
                if sealed.get('vendor_proof') and proof != sealed['vendor_proof']:
                    raise Blocked('SEALED_VENDOR_REFERENCE_DRIFT')
                sealed['vendor_proof'] = proof
            if args.phase == 'reinspect-prepared':
                if not args.preparation_evidence:
                    raise Blocked('EXPLICIT_PREPARATION_EVIDENCE_PACKET_REQUIRED')
                packet = read_pinned_json(args.preparation_evidence, args.preparation_evidence_sha256)
                sealed['preparation_link'] = preparation_link(packet, sealed, args.manifest_sha256)
                sealed['preparation_link']['packet_sha256'] = args.preparation_evidence_sha256
            if args.phase in ['attest-mount-repair', 'authorize-app2-start', 'verify-authorized-app2']:
                if not args.incident_evidence:
                    raise Blocked('MOUNT_INCIDENT_PACKET_REQUIRED')
                packet = read_pinned_json(args.incident_evidence, args.incident_evidence_sha256)
                incident_context = load_mount_incident(packet, sealed, args.manifest_sha256,
                                                      lambda raw: acceptance.crypto.crypt(raw, False))
            if args.phase in ['authorize-app2-start', 'verify-authorized-app2']:
                if not args.start_clearance:
                    raise Blocked('APP2_START_CLEARANCE_PACKET_REQUIRED')
                start_packet = read_pinned_json(args.start_clearance, args.start_clearance_sha256)
                start_clearance = load_app2_start_clearance(start_packet, sealed, incident_context)
            params = sealed['params']
            check_params(params, args, host)
            if not args.lease_pid or args.lease_pid < 2:
                raise Blocked('ROOT_HELD_EXECUTION_LEASE_REQUIRED')
            params = {**params, 'phase': args.phase, 'lease_pid': args.lease_pid}
            if incident_context:
                params['incident_app_id'] = MOUNT_INCIDENT_APP1
            if sealed.get('preparation_link'):
                params['migration_container_id'] = sealed['preparation_link']['migration_container_id']
        else:
            stored = json.loads(acceptance.crypto.crypt(acceptance.PRIVATE.read_bytes(), False))
            login = stored['login']
            uid = str(uuid.UUID(login['user']['id']))
            run_id = uuid.uuid4().hex
            params = {'old_sha': args.source_sha, 'target_sha': args.target_sha, 'user_id': uid,
                      'token_md5': hashlib.md5(login['token'].encode(), usedforsecurity=False).hexdigest(),
                      'run_id': run_id, 'new_db': 'asset_acceptance_' + run_id, 'old_db': OLD_DB,
                      'new_redis_db': None, 'parent': host.PARENT, 'pg': PG, 'redis': REDIS,
                      'stage_suffix': '' if args.stage_attempt == '1' else '-attempt-' + args.stage_attempt,
                      'settings': SETTING_KEYS, 'tenant_columns': TENANT_COLUMNS,
                      'user_columns': USER_COLUMNS, 'setting_columns': SETTING_COLUMNS, 'model_columns': MODEL_COLUMNS,
                      'empty_tables': EMPTY_TABLES, 'phase': 'inspect',
                      'endpoint_keys': ENDPOINT_KEYS, 'seed_tables': list(SEED_ROWS), 'readiness_origin': READINESS_ORIGIN,
                      'resource_guard': host.resource_guard_source()}
            stored = login = None
        definitions = '\n'.join(inspect.getsource(function) for function in [
            Blocked, parse_timestamp, published_bindings, service_endpoint, classify_consumers,
            consumer_state, target_executable_digest, target_ready, empty_root_state,
            collect_inventory, vendor_snapshot, remote_probe])
        code = ('PARAMS=' + repr(params) + '\nVENDOR_EXTENSIONS=' + repr(VENDOR_EXTENSIONS) +
                '\nVENDOR_RELATIONS=' + repr(VENDOR_RELATIONS) + '\nVENDOR_ARTIFACTS=' + repr(VENDOR_ARTIFACTS) +
                '\n') + definitions + '''
try:
    remote_probe()
except Exception as error:
    import json, traceback
    frame = next(f for f in reversed(traceback.extract_tb(error.__traceback__)) if f.filename == '<string>')
    print(json.dumps({'probe_error': type(error).__name__, 'function': frame.name, 'line': frame.lineno,
                      'safe_code': str(error) if isinstance(error, Blocked) else None}))
'''
        ast.parse(code)
        with host.connect() as client:
            live = json.loads(host.execute(client, code, 180))
        if 'probe_error' in live:
            if re.fullmatch('[A-Z_]+', live.get('safe_code') or ''):
                raise Blocked(live['safe_code'])
            raise Blocked('REMOTE_READ_CHECK_' + live['probe_error'] + '_LINE_' + str(live['line']))
        if args.phase == 'inspect':
            params['new_redis_db'] = live['redis']['selected']
            sealed = {'format': 1, 'params': params, 'inventory': live}
            if live['running_old_apps'] != [live['components']['app']['Id']] or live['target'] or not all(
                    component['State']['Running'] for component in live['components'].values()):
                raise Blocked('INSPECT_REQUIRES_EXACT_CURRENT_SOLE_ORIGINAL_STACK')
            sealed['whitelist_sha256'] = digest(auth_checks(live))
            if live['new_db_exists'] or set(live['file_states'].values()) != {'absent'} or not live['redis']['selected']:
                raise Blocked('PROPOSED_FRESH_DB_REDIS_FILE_NAMESPACE_COLLISION')
            if live['mysql_pid'] != '1518':
                raise Blocked('MYSQL_BASELINE_PID_MISMATCH')
            if live['stage'] and digest(live['stage'].get('source_migrations_lf_sha256')) != SOURCE_CHAIN_LF_SHA256:
                raise Blocked('SOURCE_ATTESTED_MIGRATION_CHAIN_REQUIRED')
            if live['stage'] and live['stage']['migrations'] != live['installed_migrations']:
                raise Blocked('TARGET_MIGRATION_CHAIN_DIFF_REQUIRES_NEW_SCHEMA_REVIEW')
            receipt['status'] = 'PARTIAL' if live['stage'] is None else 'PASS'
            receipt['target_stage'] = 'NOT_RUN' if live['stage'] is None else 'PINNED'
        else:
            if args.phase in ['authorize-app2-start', 'verify-authorized-app2']:
                receipt['authorized_app2_attestation'] = attest_authorized_app2(
                    sealed, live, incident_context, start_clearance, args.phase)
            elif args.phase == 'attest-mount-repair':
                receipt['repair_attestation'] = attest_mount_repair(sealed, live, incident_context)
            else:
                validate(args.phase, sealed, live)
            receipt['status'] = 'PASS'
            if args.phase == 'reinspect-prepared':
                # Keep original inventory, timestamps and hashes intact. Only
                # independently checked remaining-operation validity is new.
                sealed['reinspection'] = {'validated_at': live['old']['server_now'],
                                          'original_expiry_unchanged': True,
                                          'scope': 'remaining fresh-isolation operations only'}
                sealed['prepared_identity'] = live['new']['database_identity']
                receipt['oid_attestation'] = 'first_observed_after_creation'
                receipt['preparation_evidence_sha256'] = args.preparation_evidence_sha256
        receipt.update(run_id=params['run_id'], proposed_database=params['new_db'],
                       proposed_redis_db=params['new_redis_db'], proposed_file_roots=live['file_roots'],
                       schema_sha256=digest(live['old']['schema']), whitelist_sha256=sealed['whitelist_sha256'],
                       old_redis_key_counts={key: live['redis']['sizes'][key] for key in ['0', '15']},
                       observed_utc=live['observed_utc'], bind_deltas=live['bind_deltas'],
                       inventory_bounds=live['inventory_bounds'],
                       config_file_sha256=live['config_file_sha256'],
                       migration_tool=live['migrate'] or sealed['inventory']['migrate'],
                       migration_files_sha256=digest(live['installed_migrations']),
                       whitelist_counts={key: len(value) for key, value in auth_checks(live).items()})
        if args.phase in ['inspect', 'reinspect-prepared']:
            suffix = params['run_id'] if args.phase == 'inspect' else params['run_id'] + '-reinspected-' + uuid.uuid4().hex
            path = output / ('isolation-manifest-' + suffix + '.dpapi')
            with path.open('xb') as stream:
                stream.write(acceptance.crypto.crypt(json.dumps(sealed).encode(), True))
            receipt.update(private_manifest=str(path), manifest_sha256=digest(sealed))
        else:
            path = output / ('isolation-observation-' + args.phase + '-' + uuid.uuid4().hex + '.dpapi')
            with path.open('xb') as stream:
                stream.write(acceptance.crypto.crypt(json.dumps(live).encode(), True))
            receipt['private_observation'] = str(path)
    except Blocked as error:
        receipt.update(status='BLOCKED', code=str(error))
    except Exception as error:
        receipt.update(status='BLOCKED', code='UNKNOWN_OR_PARTIAL_READ_RESULT', error_type=type(error).__name__)
    # A rejected inventory is evidence too: retain it encrypted, never overwrite
    # an earlier failure or quietly replace it with a later successful report.
    if args.phase == 'inspect' and sealed is not None and 'private_manifest' not in receipt:
        path = output / ('isolation-blocked-manifest-' + uuid.uuid4().hex + '.dpapi')
        with path.open('xb') as stream:
            stream.write(acceptance.crypto.crypt(json.dumps(sealed).encode(), True))
        receipt.update(private_manifest=str(path), manifest_sha256=digest(sealed))
    if args.phase != 'inspect' and live is not None and 'probe_error' not in live and 'private_observation' not in receipt:
        path = output / ('isolation-blocked-observation-' + uuid.uuid4().hex + '.dpapi')
        with path.open('xb') as stream:
            stream.write(acceptance.crypto.crypt(json.dumps(live).encode(), True))
        receipt['private_observation'] = str(path)
    path = output / ('isolation-' + args.phase + '-' + uuid.uuid4().hex + '.json')
    with path.open('x', encoding='utf-8') as stream:
        json.dump(receipt, stream, indent=2)
    print(json.dumps({**receipt, 'receipt_path': str(path)}))
    return 0 if receipt['status'] == 'PASS' else 2


if __name__ == '__main__':
    raise SystemExit(main())
