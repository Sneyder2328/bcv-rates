import { TRPCError } from "@trpc/server";
import { z } from "zod";
import {
  CurrencyCode,
  type ExchangeRate,
  type HistoricalExchangeRate,
} from "@/generated/prisma/client";
// biome-ignore lint/style/useImportType: PrismaService must be a runtime import so NestJS can emit DI metadata for constructor injection.
import { PrismaService } from "@/prisma/prisma.service";
import { publicProcedure, router } from "@/trpc/trpc";

/**
 * Zod schema for the latest rates response.
 */
const rateSnapshotSchema = z.object({
  rate: z.string(),
  validAt: z.string(),
  fetchedAt: z.string(),
});

const latestRateSchema = z
  .object({
    rate: z.string(),
    validAt: z.string(),
    fetchedAt: z.string(),
    previousRate: z.string().nullable().optional(),
    nextPublished: rateSnapshotSchema.nullable().optional(),
  })
  .nullable();

const latestRatesResponseSchema = z.object({
  USD: latestRateSchema,
  EUR: latestRateSchema,
});

const dateInputSchema = z.object({
  date: z.iso.date(),
});

export type LatestRatesResponse = z.infer<typeof latestRatesResponseSchema>;

export type ExchangeRatesRouterConfig = {
  now?: () => Date;
  requireServerKeyForGetLatest: boolean;
};

const CARACAS_TIME_ZONE = "America/Caracas";
const CARACAS_UTC_OFFSET = "-04:00";
const ONE_DAY_MS = 24 * 60 * 60 * 1000;

function getDatePartsInTimeZone(date: Date, timeZone: string) {
  const formatter = new Intl.DateTimeFormat("en-CA", {
    timeZone,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  });

  const parts = formatter.formatToParts(date);
  const year = parts.find((part) => part.type === "year")?.value;
  const month = parts.find((part) => part.type === "month")?.value;
  const day = parts.find((part) => part.type === "day")?.value;

  if (!year || !month || !day) {
    throw new Error(`Could not derive date parts for time zone "${timeZone}".`);
  }

  return { year, month, day };
}

function getEndOfTodayInCaracas(now: Date = new Date()): Date {
  const { year, month, day } = getDatePartsInTimeZone(now, CARACAS_TIME_ZONE);
  const startOfToday = new Date(
    `${year}-${month}-${day}T00:00:00.000${CARACAS_UTC_OFFSET}`,
  );

  return new Date(startOfToday.getTime() + ONE_DAY_MS - 1);
}

function toRateSnapshot(record: ExchangeRate) {
  return {
    rate: record.rate.toString(),
    validAt: record.validAt.toISOString(),
    fetchedAt: record.fetchedAt.toISOString(),
  };
}

function getIsoCalendarDatePart(value: Date) {
  return value.toISOString().slice(0, 10);
}

function getEndOfIsoCalendarDay(value: Date) {
  return new Date(`${getIsoCalendarDatePart(value)}T23:59:59.999Z`);
}

function buildLatestRate(
  currentRate: ExchangeRate | null,
  previousRate: HistoricalExchangeRate | null,
  nextPublished: ExchangeRate | null,
) {
  if (!currentRate) {
    return null;
  }

  return {
    ...toRateSnapshot(currentRate),
    previousRate: previousRate ? previousRate.rate.toString() : null,
    nextPublished: nextPublished ? toRateSnapshot(nextPublished) : null,
  };
}

function toHistoricalRateSnapshot(record: HistoricalExchangeRate) {
  return {
    rate: record.rate.toString(),
    validAt: record.date.toISOString(),
    fetchedAt: record.fetchedAt.toISOString(),
  };
}

function buildHistoricalRate(
  activeRates: HistoricalExchangeRate[],
  nextPublished: HistoricalExchangeRate | null,
) {
  const current = activeRates[0];
  const previous = activeRates[1];

  if (!current) {
    return null;
  }

  return {
    ...toHistoricalRateSnapshot(current),
    previousRate: previous ? previous.rate.toString() : null,
    nextPublished: nextPublished
      ? toHistoricalRateSnapshot(nextPublished)
      : null,
  };
}

/**
 * Factory function to create the exchange rates router.
 * This allows us to inject the PrismaService from NestJS.
 */
export function createExchangeRatesRouter(
  prisma: PrismaService,
  config: ExchangeRatesRouterConfig,
) {
  return router({
    /**
     * Get the latest exchange rates for USD and EUR.
     * During rollout this endpoint stays public unless
     * requireServerKeyForGetLatest is true.
     */
    getLatest: publicProcedure.query(
      async ({ ctx }): Promise<LatestRatesResponse> => {
        if (config.requireServerKeyForGetLatest && !ctx.server?.trusted) {
          throw new TRPCError({
            code: "UNAUTHORIZED",
            message: "Trusted server key is required for getLatest.",
          });
        }

        const activeCutoff = getEndOfTodayInCaracas(config.now?.());

        const [
          usdCurrentRate,
          eurCurrentRate,
          usdNextPublished,
          eurNextPublished,
        ] = await Promise.all([
          prisma.exchangeRate.findFirst({
            where: {
              currency: CurrencyCode.USD,
              validAt: { lte: activeCutoff },
            },
            orderBy: [{ validAt: "desc" }, { fetchedAt: "desc" }],
          }),
          prisma.exchangeRate.findFirst({
            where: {
              currency: CurrencyCode.EUR,
              validAt: { lte: activeCutoff },
            },
            orderBy: [{ validAt: "desc" }, { fetchedAt: "desc" }],
          }),
          prisma.exchangeRate.findFirst({
            where: {
              currency: CurrencyCode.USD,
              validAt: { gt: activeCutoff },
            },
            orderBy: [{ validAt: "asc" }, { fetchedAt: "desc" }],
          }),
          prisma.exchangeRate.findFirst({
            where: {
              currency: CurrencyCode.EUR,
              validAt: { gt: activeCutoff },
            },
            orderBy: [{ validAt: "asc" }, { fetchedAt: "desc" }],
          }),
        ]);

        const [usdHistoricalRates, eurHistoricalRates] = await Promise.all([
          usdCurrentRate
            ? prisma.historicalExchangeRate.findMany({
                where: {
                  currency: CurrencyCode.USD,
                  date: { lte: getEndOfIsoCalendarDay(usdCurrentRate.validAt) },
                },
                orderBy: [{ date: "desc" }, { fetchedAt: "desc" }],
                take: 2,
              })
            : Promise.resolve([]),
          eurCurrentRate
            ? prisma.historicalExchangeRate.findMany({
                where: {
                  currency: CurrencyCode.EUR,
                  date: { lte: getEndOfIsoCalendarDay(eurCurrentRate.validAt) },
                },
                orderBy: [{ date: "desc" }, { fetchedAt: "desc" }],
                take: 2,
              })
            : Promise.resolve([]),
        ]);

        return {
          USD: buildLatestRate(
            usdCurrentRate,
            usdHistoricalRates[1] ?? null,
            usdNextPublished,
          ),
          EUR: buildLatestRate(
            eurCurrentRate,
            eurHistoricalRates[1] ?? null,
            eurNextPublished,
          ),
        };
      },
    ),
    getByDate: publicProcedure
      .input(dateInputSchema)
      .query(async ({ input }): Promise<LatestRatesResponse> => {
        const selectedDay = new Date(`${input.date}T23:59:59.999Z`);

        const [usdRates, eurRates, usdNextPublished, eurNextPublished] =
          await Promise.all([
            prisma.historicalExchangeRate.findMany({
              where: {
                currency: CurrencyCode.USD,
                date: { lte: selectedDay },
              },
              orderBy: [{ date: "desc" }, { fetchedAt: "desc" }],
              take: 2,
            }),
            prisma.historicalExchangeRate.findMany({
              where: {
                currency: CurrencyCode.EUR,
                date: { lte: selectedDay },
              },
              orderBy: [{ date: "desc" }, { fetchedAt: "desc" }],
              take: 2,
            }),
            prisma.historicalExchangeRate.findFirst({
              where: {
                currency: CurrencyCode.USD,
                date: { gt: selectedDay },
              },
              orderBy: [{ date: "asc" }, { fetchedAt: "desc" }],
            }),
            prisma.historicalExchangeRate.findFirst({
              where: {
                currency: CurrencyCode.EUR,
                date: { gt: selectedDay },
              },
              orderBy: [{ date: "asc" }, { fetchedAt: "desc" }],
            }),
          ]);

        return {
          USD: buildHistoricalRate(usdRates, usdNextPublished),
          EUR: buildHistoricalRate(eurRates, eurNextPublished),
        };
      }),
  });
}

export type ExchangeRatesRouter = ReturnType<typeof createExchangeRatesRouter>;
