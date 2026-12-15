# Protected source cache browser validation

Actual headless Microsoft Edge rendered real DOM using the production protected
file utilities. The source authorization HTTP routes were mocked; this is not
live backend/model acceptance.

Four scenarios passed: a scoped source card fetches its exact message route again
before preview; switching account/message makes an old card unusable; a later
403 does not dispatch an old cached preview; logout discards an in-flight source
response. No page errors were observed. Screenshots and request paths are saved
beside the result receipt; authorization token values are not recorded.

The fixture owns and terminates only its Vite process tree. The browser fixture
was uncommitted when executed; the receipt records exact production utility and
fixture file hashes. The `source_commit` identifies the production cache change.

The coordinator also ran 78 combined frontend source/scope/cache tests, Vue
typecheck and production build. Final logs are in `../frontend-cache-integration-final/`.
The initial run passed its tests but failed typecheck because a test helper
incorrectly required localStorage methods on a Map. That signature was corrected;
the initial failure remains in `../frontend-cache-integration/`.
