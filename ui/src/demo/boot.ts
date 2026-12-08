import { installDemoTransport } from './transport';

if (import.meta.env.MODE === 'demo') {
  installDemoTransport();
}
