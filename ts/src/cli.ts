#!/usr/bin/env node
import {
  cliHelpText,
  defaultConfig,
  parseCliArgs,
  validateConfig,
} from './config/config.js';
import { createStderrLogger } from './orchestrator/manager.js';
import { createControlPlane } from './server.js';

async function main(): Promise<void> {
  const logger = createStderrLogger();
  const defaults = defaultConfig();

  let parsed;
  try {
    parsed = parseCliArgs(process.argv.slice(2), defaults);
  } catch (err) {
    logger.error('invalid flags', { error: err });
    process.stderr.write(cliHelpText(defaults));
    process.exit(2);
  }

  if (parsed.help) {
    process.stdout.write(cliHelpText(defaults));
    process.exit(0);
  }

  let validated;
  try {
    validated = validateConfig(parsed.config);
  } catch (err) {
    logger.error('invalid configuration', { error: err });
    process.exit(1);
  }

  let app;
  try {
    app = createControlPlane(validated, { logger });
  } catch (err) {
    logger.error('failed to initialize dsh-cloud', { error: err });
    process.exit(1);
  }

  let shuttingDown = false;
  const triggerShutdown = () => {
    if (shuttingDown) return;
    shuttingDown = true;
    void app.shutdown().finally(() => {
      process.exit(0);
    });
  };

  process.on('SIGINT', triggerShutdown);
  process.on('SIGTERM', triggerShutdown);

  try {
    await app.start();
  } catch (err) {
    logger.error('dsh-cloud server failed', { error: err });
    try {
      await app.shutdown();
    } catch {
      // ignore
    }
    process.exit(1);
  }
}

void main();
