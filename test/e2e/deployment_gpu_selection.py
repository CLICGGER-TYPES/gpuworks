"""Single-node GPU selection in the scheduling section and the existing resource editor.

Run with built server/agent binaries and Chrome. The node reports synthetic cards
and records launches; this configuration-only case uses the Save only action.
"""
import json
import os
import re
import shutil
import subprocess
from pathlib import Path

from playwright.sync_api import expect

from deployment_flow_env import stop, wait_until
from deployment_sleep_wake import wait_online
from local_browser_fixture import ROOT, digest, http
from local_business_runner import case_parser, checked, run_case


DEPLOYMENTS = "/api/v1/deployments"
NODES = "/api/v1/nodes"
MODELS = "/api/v1/models"
CONTRACT = "gpuworks/deployment/gpu-selection"


def prepare(server, token, run_id, report, holder, agent_bin, artifacts):
    prefix = f"e2e-{run_id}-gpu-selection"
    resources = report["owned_resources"] = []

    def create(collection, suffix, fields, *, endpoint=None):
        name = prefix + "-" + suffix
        resource = {"collection": collection, "name": name}
        resources.append(resource)
        code, data = http(server.base, "POST", endpoint or collection, token, {**fields, "name": name})
        if collection == NODES:
            artifacts.remember(data.get("token"))
            resource["id"] = data.get("node", {}).get("uuid")
        else:
            resource["id"] = data.get("id")
        checked(code in (200, 201) and resource["id"], f"create {name}: HTTP {code}")
        return data

    created = create(NODES, "node", {"server_url": server.base})
    node = created["node"]["uuid"]
    state = artifacts.private / "agent-state"
    state.mkdir()
    holder["log"] = (artifacts.private / "agent.log").open("w")
    report["agent_binary_sha256"] = digest(agent_bin)
    holder["agent"] = subprocess.Popen(
        [str(agent_bin.resolve()), "run", "--server", server.base, "--token", created["token"], "--state", str(state)],
        stdout=holder["log"], stderr=subprocess.STDOUT, env={**os.environ, "GPUWORKS_FAKE_GPU": "A100x3,24576",
            "GPUWORKS_FAKE_RUNTIME_RECORD": str(artifacts.private / "workload.json")})
    wait_online(server.base, token, node, holder["agent"])

    weights = server.storage_root / (prefix + "-weights")
    shutil.copytree(ROOT / "test/e2e/testdata/fake-model", weights)
    model = create(MODELS, "model", {"node_uuid": node, "path": str(weights), "source_id": "e2e/" + prefix},
                   endpoint=MODELS + "/local")
    common = {"model_id": model["id"], "replicas": 1, "quick_params": {"max_model_len": 256}}
    manual = create(DEPLOYMENTS, "manual", {**common, "served_name": prefix + "-manual", "node_uuid": node,
                    "placement_mode": "manual", "placement": {"tp": 1, "gpu_indexes": [0]}})
    auto = create(DEPLOYMENTS, "auto", {**common, "served_name": prefix + "-auto", "placement_mode": "auto"})
    return manual["id"], auto["id"]


def cleanup(server, token, report, holder):
    owned = report.get("owned_resources", [])
    for resource in reversed(owned.copy()):
        collection, name = resource["collection"], resource["name"]
        try:
            if collection == NODES:
                stop(holder.get("agent"))
            ident = resource.get("id")
            if not ident:
                code, listed = http(server.base, "GET", collection, token)
                checked(code == 200, f"recover {name}: HTTP {code}")
                matches = [row for row in listed["items"] if row["name"] == name]
                if not matches:
                    owned.remove(resource)
                    continue
                checked(len(matches) == 1, f"ambiguous fixture name: {name}")
                ident = matches[0]["uuid" if collection == NODES else "id"]
            path = f"{collection}/{ident}"
            code, _ = http(server.base, "DELETE", path + ("?force=true" if collection == NODES else ""), token)
            checked(code in (200, 202, 204, 404), f"delete {name}: HTTP {code}")
            wait_until(lambda: http(server.base, "GET", path, token)[0] == 404, f"{name} deleted")
            owned.remove(resource)
        except Exception as error:
            report["remaining_resources"].append({**resource, "state": str(error), "reclaim": f"delete only {name}"})
    return not report["remaining_resources"]


def test_gpu_selection(page, context, server, artifacts, report, locale, fixture, token, holder):
    manual_id, auto_id = fixture
    labels = ROOT / "ui/src/i18n/locales" / locale
    detail = json.loads((labels / "deployments.json").read_text())["detail"]
    selection = detail["placement"]["gpuSelection"]
    deploy = json.loads((labels / "deploy.json").read_text())
    edit = deploy["edit"]
    context.add_init_script(f"localStorage.setItem('gpuworks.locale', {json.dumps(locale)})")
    login = context.request.post(server.base + "/api/v1/auth/login",
                                 data={"username": "admin", "password": "gpuworks-test-password-2026"})
    checked(login.status == 200, "browser login failed")
    for cookie in context.cookies():
        artifacts.remember(cookie["value"])

    link = page.get_by_role("link", name=selection["edit"], exact=True)
    picker = page.get_by_role("combobox", name=deploy["resource"]["gpuSelection"], exact=True)
    saved, submitted = [], []
    drafts = []
    page.on("request", lambda r: drafts.append(r.url) if r.url.endswith("/draft") else None)

    def open_detail(ident, mode, placement):
        path = f"{DEPLOYMENTS}/{ident}"
        before = len(drafts)
        with page.expect_response(lambda r: r.url == server.base + path and r.request.method == "GET") as read:
            page.goto(f"{server.base}/deployments?deployment={ident}")
        checked(read.value.status == 200, f"browser read {path}: HTTP {read.value.status}")
        cards = read.value.json()["gpu_selection"]
        indexes = (placement or {}).get("gpus") or (placement or {}).get("gpu_indexes")
        checked(cards.get("indexes") == indexes and cards["editable"] == (mode == "manual"),
                f"GET {path}: wanted {mode} {indexes}, received {cards}")
        text = selection["pinned"].replace("{{indexes}}", ", ".join(map(str, indexes))) if indexes else selection["auto"]
        # A newly starting service opens its instance tab. Return to the
        # scheduling section as a user would before inspecting the cards.
        page.get_by_role("tab", name=detail["title"], exact=True).click()
        scheduling = page.locator("section").filter(has=page.get_by_role("heading", name=detail["schedulingInformation"], exact=True))
        expect(scheduling.get_by_text(text, exact=True)).to_be_visible()
        expect(link).to_have_count(1 if mode == "manual" else 0)
        checked(len(drafts) == before, "opening the detail fetched an edit draft")

    def open_editor():
        link.click()
        expect(page).to_have_url(f"{server.base}/deploy?edit={manual_id}&focus=gpu_indexes")
        expect(page.get_by_role("tab", name=deploy["page"]["step"]["resource"], exact=True)).to_have_attribute("aria-selected", "true")
        expect(picker).to_be_visible()

    def save(placement, *, expected_request=None):
        url = f"{server.base}{DEPLOYMENTS}/{manual_id}"
        with page.expect_response(lambda r: r.request.method == "PUT" and r.url == url + "?dry_run=1") as preview:
            page.get_by_role("button", name=edit["review"], exact=True).click()
        checked(preview.value.status == 200, "edit preview failed")
        dialog = page.get_by_role("dialog", name=edit["confirm"]["title"])
        only = dialog.get_by_role("radio", name=edit["apply"]["none"]["label"], exact=False)
        expect(dialog).to_be_visible()
        options = preview.value.json()["apply_options"]
        checked("none" in options or preview.value.json()["default_apply"] == "none", f"save-only missing from {options}")
        if options:
            only.check()
            expect(only).to_be_checked()
        with page.expect_response(lambda r: r.url == url and r.request.method == "PUT") as put:
            dialog.get_by_role("button", name=edit["ok"]["save"], exact=True).click()
        body = put.value.request.post_data_json
        effective_apply = body.get("apply", preview.value.json()["default_apply"])
        checked(put.value.status == 200 and effective_apply == "none" and not body.get("start") and not body.get("wake"),
                "expected a save-only edit")
        checked(body["deployment"] == preview.value.request.post_data_json["deployment"],
                "the saved deployment differs from its preview")
        checked(body["base_revision"] == preview.value.request.post_data_json["base_revision"], "revision changed")
        checked(body["deployment"]["placement"] == (expected_request or placement) and body["deployment"]["start_timeout_sec"] == 900,
                "the submitted edit changed the timeout or selection")
        code, readback = http(server.base, "GET", f"{DEPLOYMENTS}/{manual_id}/draft", token)
        checked(code == 200 and readback["deployment"]["placement"] == placement
                and readback["deployment"]["start_timeout_sec"] == 900,
                f"GET {DEPLOYMENTS}/{manual_id}/draft HTTP {code}: expected {placement}, got "
                f"{readback.get('deployment', {}).get('placement')}")
        submitted.append(body["deployment"]["placement"])
        saved.append(placement)
        open_detail(manual_id, "manual", placement)

    open_detail(auto_id, "auto", None)
    plan = {"tp": 1, "gpu_indexes": [0]}
    open_detail(manual_id, "manual", plan)
    open_editor()
    expect(page.get_by_role("tabpanel", name=deploy["page"]["step"]["resource"], exact=True).get_by_text(re.compile(r"^GPU 0 · "))).to_be_visible()
    page.get_by_role("tab", name=deploy["page"]["step"]["runtime"], exact=True).click()
    timeout = page.get_by_role("spinbutton", name=deploy["containerOverrides"]["startTimeout"])
    timeout.fill("900")
    timeout.press("Tab")
    save(plan, expected_request={"tp": 1, "gpus": [0]})
    open_editor()
    picker.click()
    picker.press("Backspace")
    page.get_by_text(re.compile(r"^GPU 2 · ")).filter(visible=True).click()
    picker.press("Escape")
    save({"tp": 1, "gpus": [2]})
    open_editor()
    picker.click()
    picker.press("Backspace")
    picker.press("Escape")
    save({"tp": 1})

    # Another session removes the fixed node while this detail stays open.
    path = f"{DEPLOYMENTS}/{manual_id}"
    with page.expect_response(lambda r: r.url == server.base + path and r.request.method == "GET") as reread:
        code, _ = http(server.base, "PUT", path + "/requirements", token, {"node_requirements": {}})
        checked(code == 200, f"replace node requirements: HTTP {code}")
    checked(reread.value.status == 200 and reread.value.json()["gpu_selection"] == {"editable": False, "cloneable": False},
            "open detail did not reload the automatic placement mode")
    expect(link).to_have_count(0)
    report["evidence"].extend([{"layer": "ui", "modes": ["auto", "manual"], "reopened": len(saved), "mode_after_requirements_edit": "auto"},
                               {"layer": "request", "preview_and_save_placements": submitted},
                               {"layer": "persistence", "draft_placements": saved, "start_timeout_sec": 900}])


if __name__ == "__main__":
    args = case_parser(__doc__).parse_args()
    raise SystemExit(run_case(args, contract_id=CONTRACT, manifest="test/e2e/coverage/deployment-gpu-selection.json",
                              test_file=Path(__file__), prepare=prepare, exercise=test_gpu_selection, cleanup=cleanup,
                              helpers=("test/e2e/deployment_flow_env.py", "test/e2e/deployment_sleep_wake.py"),
                              docker_required=False))
