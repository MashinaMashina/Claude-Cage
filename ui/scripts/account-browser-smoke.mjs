import assert from "node:assert/strict";
import { createWorkbench } from "./workbench-fixture.mjs";

const id = "b".repeat(24);
const browserInstance = {
  id, account_id: id, number: 1, label: "研发浏览器", proxy_node_id: "fixture-node",
  browser_profile: true, browser_only: true, running: true, generation: 1,
};
const actions = [];
let created = false;
const { page, browser, errors } = await createWorkbench({
  beforeNavigate: async (page, state) => {
    state.status.account_desktops_supported = true;
    state.status.vm_running = state.status.ready = true;
    await page.route("**/api/claude-accounts*", route => route.fulfill({ json: {
      accounts: created ? [{ ...browserInstance, source: "managed", status: "signed_out", desktop_instance_id: id }] : [],
      detection_status: "signed_out",
    }}));
    await page.route("**/api/claude-account-browsers", route => {
      assert.deepEqual(route.request().postDataJSON(), { label: "研发浏览器", proxy_node_id: "fixture-node" });
      created = true;
      return route.fulfill({ json: browserInstance });
    });
    await page.route("**/api/desktop-instances", route => route.fulfill({ json: {
      supported: true, instances: created ? [browserInstance] : [], accounts: [], redirects: {},
    }}));
    await page.route("**/api/desktop-instances/" + id + "/browser*", route => {
      const action = new URL(route.request().url()).pathname.split("/").at(-1);
      if (action !== "browser" && action !== "browser-ip" && action !== "browser-claude") return route.fallback();
      actions.push(action);
      return route.fulfill({ json: { id: action, running: false } });
    });
    await page.route("**/api/desktop-instances/" + id + "/vnc-credentials",
      route => route.fulfill({ json: { native_input: false, display_scale: 1 } }));
    await page.route("**/api/terminals", route => {
      if (route.request().method() !== "POST") return route.fallback();
      const request = route.request().postDataJSON();
      assert.equal(request.claude_account_id, id);
      assert.equal(request.kind, "claude-login");
      assert.equal(request.background_login, true);
      state.terminals = [{ id: "fixture-login", kind: "claude-login", background_login: true, claude_account_id: id }];
      actions.push("code-login");
      return route.fulfill({ json: state.terminals[0] });
    });
  },
});
try {
  const accountPage = page.getByRole("main", { name: "Claude 账号管理", exact: true });
  await page.getByRole("navigation", { name: "主导航" }).getByRole("button", { name: "Claude 账号管理", exact: true }).click();
  await accountPage.getByRole("button", { name: "添加账号", exact: true }).click();
  await accountPage.getByRole("button", { name: "先在浏览器核验出口" }).click();
  await accountPage.getByLabel("账号浏览器名称").fill("研发浏览器");
  const exit = accountPage.getByRole("combobox", { name: "新账号出口" });
  const submit = accountPage.getByRole("button", { name: "创建并打开浏览器" });
  const closed = await submit.boundingBox();
  await exit.focus();
  await exit.press("Enter");
  await page.getByRole("option", { name: "测试节点" }).waitFor();
  assert.deepEqual(await submit.boundingBox(), closed);
  await exit.press("Escape");
  assert.equal(await exit.getAttribute("aria-expanded"), "false");
  assert.equal(await exit.evaluate(element => element === document.activeElement), true);
  await exit.press("Enter");
  await exit.press("ArrowDown");
  await exit.press("Enter");
  await exit.click();
  assert.equal(await page.getByRole("option", { name: "测试节点" }).getAttribute("aria-selected"), "true");
  await exit.press("Escape");
  assert.deepEqual(await submit.boundingBox(), closed);
  if (process.env.CAGE_TEST_CAPTURE) await accountPage.screenshot({ path: process.env.CAGE_TEST_CAPTURE });
  assert.deepEqual(actions, []);
  await accountPage.getByRole("button", { name: "创建并打开浏览器" }).click();

  const pane = page.getByRole("region", { name: "#01 研发浏览器" });
  await pane.getByText("账号出口 · 测试节点").waitFor();
  await pane.getByRole("button", { name: "查询出口 IP" }).click();
  await pane.getByRole("button", { name: "claude.ai" }).click();
  await pane.getByRole("button", { name: "授权 Code" }).click();
  await pane.getByRole("button", { name: "取消授权" }).waitFor();
  assert.deepEqual(actions, ["browser", "browser-ip", "browser-claude", "code-login"]);
  assert.deepEqual(errors, []);
} finally {
  await browser.close();
}
