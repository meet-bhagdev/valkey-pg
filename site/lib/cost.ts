// Read-tier costs for the two setups.
//
// Source: AWS Price List API, on-demand list prices in us-east-1, retrieved
// December 29, 2026. A month is 730 hours. Data transfer, backups, snapshots
// and discounts (Savings Plans, reserved) are excluded.

export const PRICE_SOURCE = "AWS Price List API, on-demand, us-east-1, December 29, 2026";
export const HOURS_PER_MONTH = 730;

/** RDS for PostgreSQL db.r8g.2xlarge, Single-AZ, per hour. */
export const RDS_R8G_2XL_HOURLY = 0.956;
/** RDS gp3 storage per GB-month. */
export const RDS_GP3_GB_MONTH = 0.115;
/** gp3 provisioned on each RDS instance; 12,000 IOPS and 500 MiB/s are included at this size. */
export const RDS_STORAGE_GB = 400;
/** ElastiCache for Valkey cache.r8g.xlarge node, per hour. */
export const VALKEY_R8G_XL_HOURLY = 0.3511;
/** EC2 c8g.2xlarge Linux (the valkey-pg proxy host), per hour. */
export const EC2_C8G_2XL_HOURLY = 0.31904;
/** EBS gp3 per GB-month. */
export const EBS_GP3_GB_MONTH = 0.08;
/** Root volume on the proxy host. */
export const PROXY_ROOT_GB = 20;

export interface CostLine {
  item: string;
  detail: string;
  monthly: number;
}

const monthly = (hourly: number) => hourly * HOURS_PER_MONTH;

/** `count` RDS for PostgreSQL db.r8g.2xlarge instances, each with 400 GB of gp3. */
function rdsInstanceLines(role: string, count: number): CostLine[] {
  const n = count === 1 ? "" : `${count} × `;
  return [
    {
      item: `${n}${role}, db.r8g.2xlarge`,
      detail: `$${RDS_R8G_2XL_HOURLY.toFixed(3)} an hour${count === 1 ? "" : " each"}`,
      monthly: count * monthly(RDS_R8G_2XL_HOURLY),
    },
    {
      item: `${n}${RDS_STORAGE_GB} GB gp3 storage`,
      detail: `$${RDS_GP3_GB_MONTH.toFixed(3)} per GB-month`,
      monthly: count * RDS_STORAGE_GB * RDS_GP3_GB_MONTH,
    },
  ];
}

/** The left read tier: `replicas` RDS read replicas. */
export function rdsTier(replicas: number): CostLine[] {
  return rdsInstanceLines("RDS read replica", replicas);
}

export const VALKEY_TIER: CostLine[] = [
  {
    item: "ElastiCache for Valkey, cache.r8g.xlarge",
    detail: `$${VALKEY_R8G_XL_HOURLY.toFixed(4)} an hour`,
    monthly: monthly(VALKEY_R8G_XL_HOURLY),
  },
  {
    item: "Proxy host, EC2 c8g.2xlarge",
    detail: `$${EC2_C8G_2XL_HOURLY.toFixed(5)} an hour`,
    monthly: monthly(EC2_C8G_2XL_HOURLY),
  },
  {
    item: `${PROXY_ROOT_GB} GB gp3 root volume`,
    detail: `$${EBS_GP3_GB_MONTH.toFixed(2)} per GB-month`,
    monthly: PROXY_ROOT_GB * EBS_GP3_GB_MONTH,
  },
];

/** The shared primary. Same on both sides, so it is in neither read tier. */
export const PRIMARY: CostLine[] = rdsInstanceLines("Primary", 1);

export const sumMonthly = (lines: CostLine[]) => lines.reduce((a, l) => a + l.monthly, 0);

/** One RDS read replica with its storage: $743.88 a month. */
export const RDS_REPLICA_MONTHLY = sumMonthly(rdsTier(1));
export const VALKEY_TIER_MONTHLY = sumMonthly(VALKEY_TIER); // $490.80
export const VALKEY_TIER_HOURLY = VALKEY_TIER_MONTHLY / HOURS_PER_MONTH; // $0.672
export const PRIMARY_MONTHLY = sumMonthly(PRIMARY); // $743.88

/** Left read tier per month: 3 replicas is $2,231.64. */
export const rdsTierMonthly = (replicas: number) => replicas * RDS_REPLICA_MONTHLY;
/** Left read tier per hour: 3 replicas is $3.057. */
export const rdsTierHourly = (replicas: number) => rdsTierMonthly(replicas) / HOURS_PER_MONTH;

/** How much less the Valkey read tier costs than the RDS one, percent (78 with 3 replicas). */
export const valkeySavingsPct = (replicas: number) => (1 - VALKEY_TIER_MONTHLY / rdsTierMonthly(replicas)) * 100;

/** The Valkey side with a second proxy host and a cache replica for availability: $981.60. */
export const VALKEY_TIER_HA_MONTHLY = 2 * VALKEY_TIER_MONTHLY;
/** How far the available Valkey side stays below the left (56 with 3 replicas). */
export const valkeyHaSavingsPct = (replicas: number) => (1 - VALKEY_TIER_HA_MONTHLY / rdsTierMonthly(replicas)) * 100;

/** Read-tier cost per million reads served at a given rate, or null at ~0 reads/s. */
export function costPerMillionReads(tierHourly: number, readsPerSecond: number | null): number | null {
  if (readsPerSecond === null || readsPerSecond < 1) return null;
  return (tierHourly / (readsPerSecond * 3600)) * 1_000_000;
}

const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", minimumFractionDigits: 2, maximumFractionDigits: 2 });

export function fmtUsd(x: number): string {
  return usd.format(x);
}

const usd3 = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", minimumFractionDigits: 3, maximumFractionDigits: 3 });

/** Hourly rates read better with a third decimal: $3.057, $0.672. */
export function fmtUsdHourly(x: number): string {
  return usd3.format(x);
}
