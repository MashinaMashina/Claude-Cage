import assert from "node:assert/strict";
import { createWorkbench } from "./workbench-fixture.mjs";

let retryRequest;
const pendingRetry = new Promise(resolve => { retryRequest = resolve; });
let callCount = 0;
const { page, browser } = await createWorkbench({
  beforeNavigate(page, state) {
    state.status.ready = state.status.vm_running = true;
    return page.route("**/api/vnc-credentials", route => {
      if (++callCount === 1) return route.fulfill({ status: 503, body: "display offline" });
      retryRequest(route);
    });
  },
});

try {
  await page.getByRole("button", { name: "打开浏览器", exact: true }).click();
  const heading = page.getByRole("heading", { name: "画面连接已断开", exact: true });
  const reconnect = page.getByRole("button", { name: "重新连接画面", exact: true });
  await heading.waitFor();
  const original = await heading.boundingBox();
  await reconnect.click();
  const request = await pendingRetry;
  await page.locator(".view-overlay svg.spin").waitFor();
  assert.ok(await heading.isVisible());
  assert.ok(await reconnect.isVisible());
  assert.deepEqual(await heading.boundingBox(), original);
  await request.fulfill({ status: 503, body: "display offline" });
  console.log("Display retry preserves its heading and reconnect button while credentials are pending.");
} finally {
  await browser.close();
}
