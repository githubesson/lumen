"""Load a separate copy of the extension for each group of route tests."""

import importlib
import sys
import types
from unittest.mock import AsyncMock, patch

from fastapi import FastAPI


def load_extension():
    hifi = types.ModuleType("main")
    hifi.app = FastAPI()
    hifi.TOKEN_FILE = "/nonexistent/lumen-test-token.json"
    hifi._creds = []
    hifi._catalog_cred = None
    hifi._refresh_locks = {}
    hifi.COUNTRY_CODE = "US"
    hifi.make_request = AsyncMock()
    hifi.authed_get_json = AsyncMock()
    auth = types.ModuleType("tidal_auth")
    auth.tidal_auth = types.SimpleNamespace()
    with patch.dict(sys.modules, {"main": hifi, "tidal_auth": auth}):
        sys.modules.pop("lumen_hifi", None)
        return hifi, importlib.import_module("lumen_hifi")
