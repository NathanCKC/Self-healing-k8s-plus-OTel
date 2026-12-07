import http from 'k6/http';
import { check } from 'k6';

export const options = {
  noVUConnectionReuse: true,
  scenarios: {
    open: {
      executor: 'constant-arrival-rate',  // OPEN model: a fixed arrival rate
      rate: 250,                          // 250 new requests...
      timeUnit: '1s',                     // ...per second, however slow the service is
      duration: '3m',
      preAllocatedVUs: 100,               // users ready at the start
      maxVUs: 600,                        // k6 adds more if requests take longer
    },
  },
};

export default function () {
  const res = http.get('http://gateway:8080/work');
  check(res, {
    'status 200': (r) => r.status === 200,
    'status 503': (r) => r.status === 503,
    'status 504': (r) => r.status === 504,
  });
}