import type { Manager } from "../vendor/amcore-hiro-ts/dist/index.js";

export async function accountRegions(manager: Manager): Promise<string[]> {
  await manager.reload();
  const regions = new Set<string>();
  for (const account of manager.listAccounts()) {
    const region = (account.region || account.storefront || "").trim().toLowerCase();
    if (region) regions.add(region);
  }
  return [...regions];
}
